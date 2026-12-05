package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/openchami/magellan/internal/format"
	"github.com/openchami/magellan/internal/idempotency"
	magellan "github.com/openchami/magellan/pkg"
	"github.com/openchami/magellan/pkg/bmc"
	"github.com/rs/zerolog/log"
	"github.com/stmcginnis/gofish/schemas"
)

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

// handleInventory crawls one or more BMCs for Redfish inventory and returns the
// same collect-format JSON array that `magellan collect` emits, so the response
// can be piped directly into `magellan send`.
//
// Request body (any of the following):
//
//	{"bmc": "https://bmc1"}                  // a single BMC
//	{"bmcs": ["https://bmc1", "https://bmc2"]} // multiple BMCs
//	["https://bmc1", "https://bmc2"]          // a bare JSON array of BMC URLs
func (s *Server) handleInventory(w http.ResponseWriter, r *http.Request) {
	// Read the raw body so we can accept either a bare JSON array of BMC URLs
	// or an object with "bmc"/"bmcs" fields.
	raw, err := readBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not read request body: "+err.Error())
		return
	}
	bmcURIs, err := parseInventoryTargets(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(bmcURIs) == 0 {
		writeError(w, http.StatusBadRequest, "at least one BMC is required (field 'bmc', 'bmcs', or a JSON array of URLs)")
		return
	}

	// Build the asset list. Each BMC URL is parsed into the Host/Port split that
	// the collector expects.
	assets := make([]magellan.RemoteAsset, 0, len(bmcURIs))
	for _, u := range bmcURIs {
		asset, err := bmcToAsset(u)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		assets = append(assets, asset)
	}

	insecure := s.svc.Insecure || isInsecureRequest(r)
	concurrency := len(assets)
	if concurrency < 1 {
		concurrency = 1
	}
	params := &magellan.CollectParams{
		Concurrency:  concurrency,
		Insecure:     insecure,
		SecretStore:  s.svc.Secrets,
		OutputFormat: format.FORMAT_JSON,
	}
	collection, err := s.svc.Collect(assets, params)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if collection == nil {
		collection = []map[string]any{}
	}
	// The collect-format array is written directly (not wrapped) so it matches
	// what `magellan send` accepts.
	writeJSON(w, http.StatusOK, collection)
}

// readBody reads the entire request body.
func readBody(r *http.Request) ([]byte, error) {
	defer func() { _ = r.Body.Close() }()
	return io.ReadAll(r.Body)
}

// parseInventoryTargets accepts either a bare JSON array of BMC URL strings or
// an object with "bmc" (single) and/or "bmcs" (array) fields, and returns the
// normalized list of BMC URLs.
func parseInventoryTargets(raw []byte) ([]string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, nil
	}

	// Bare JSON array of strings.
	if strings.HasPrefix(trimmed, "[") {
		var urls []string
		if err := json.Unmarshal([]byte(trimmed), &urls); err != nil {
			return nil, fmt.Errorf("invalid JSON array of BMC URLs: %v", err)
		}
		return urls, nil
	}

	// Object form.
	var obj struct {
		BMC  string   `json:"bmc"`
		BMCs []string `json:"bmcs"`
	}
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return nil, fmt.Errorf("invalid JSON body: %v", err)
	}
	urls := append([]string{}, obj.BMCs...)
	if obj.BMC != "" {
		urls = append([]string{obj.BMC}, urls...)
	}
	return urls, nil
}

// bmcToAsset parses a BMC base URL into the RemoteAsset shape the collector
// expects (Host holds scheme://host, Port holds the port).
func bmcToAsset(raw string) (magellan.RemoteAsset, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return magellan.RemoteAsset{}, fmt.Errorf("invalid BMC URL %q: %v", raw, err)
	}
	if u.Scheme == "" || u.Host == "" {
		return magellan.RemoteAsset{}, fmt.Errorf("invalid BMC URL %q: must include scheme and host", raw)
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "http" {
			port = "80"
		} else {
			port = "443"
		}
	}
	portNum, err := strconv.Atoi(port)
	if err != nil {
		return magellan.RemoteAsset{}, fmt.Errorf("invalid port in BMC URL %q: %v", raw, err)
	}
	return magellan.RemoteAsset{
		Host:        fmt.Sprintf("%s://%s", u.Scheme, u.Hostname()),
		Port:        portNum,
		Protocol:    "tcp",
		State:       true,
		Timestamp:   time.Now(),
		ServiceType: magellan.BMC,
	}, nil
}

// handlePowerState returns the power state of a ComputerSystem.
// Query: ?bmc=<url>&system=<id>.
func (s *Server) handlePowerState(w http.ResponseWriter, r *http.Request) {
	bmcURI, systemID, ok := powerTarget(w, r)
	if !ok {
		return
	}
	insecure := s.svc.Insecure || isInsecureRequest(r)
	state, err := s.svc.PowerState(r.Context(), bmcURI, systemID, insecure)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"bmc":        bmcURI,
		"system":     systemID,
		"powerState": state,
	})
}

// handleResetTypes returns the reset types a ComputerSystem advertises.
// Query: ?bmc=<url>&system=<id>.
func (s *Server) handleResetTypes(w http.ResponseWriter, r *http.Request) {
	bmcURI, systemID, ok := powerTarget(w, r)
	if !ok {
		return
	}
	insecure := s.svc.Insecure || isInsecureRequest(r)
	types, err := s.svc.ResetTypes(r.Context(), bmcURI, systemID, insecure)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"bmc":        bmcURI,
		"system":     systemID,
		"resetTypes": types,
	})
}

// maxIdempotencyKeyLength bounds caller-supplied idempotency keys so a huge key
// cannot bloat the store.
const maxIdempotencyKeyLength = 255

// powerActionRequest is the body for POST /v1/power.
type powerActionRequest struct {
	BMC    string `json:"bmc"`
	System string `json:"system"`
	// Exactly one of Operation (vendor-neutral, with fallback/escalation) or
	// ResetType (raw Redfish token) must be set.
	Operation string `json:"operation,omitempty"`
	ResetType string `json:"resetType,omitempty"`
	// Wait confirms the operation reached its target power state (operations
	// only; not valid with a raw ResetType).
	Wait bool `json:"wait,omitempty"`
	// TimeoutSeconds bounds the confirmation phase when Wait is true.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
	// IdempotencyKey is a caller-generated key. Repeating a request with the
	// same key within its validity window returns the first request's stored
	// result without issuing another BMC action. A key reused for a different
	// target or action is rejected. Empty disables idempotency for the request.
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
}

// handlePowerAction issues a power operation or raw reset, optionally confirming
// the resulting power state. When the request carries an idempotency key the
// BMC action is executed at most once per key: concurrent and retried
// submissions merge onto the leader request or replay its recorded terminal
// response.
func (s *Server) handlePowerAction(w http.ResponseWriter, r *http.Request) {
	var req powerActionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.BMC == "" || req.System == "" {
		writeError(w, http.StatusBadRequest, "fields 'bmc' and 'system' are required")
		return
	}
	if (req.Operation == "") == (req.ResetType == "") {
		writeError(w, http.StatusBadRequest, "exactly one of 'operation' or 'resetType' is required")
		return
	}
	key := strings.TrimSpace(req.IdempotencyKey)
	if req.IdempotencyKey != "" {
		if key == "" {
			writeError(w, http.StatusBadRequest, "'idempotencyKey' must not be blank")
			return
		}
		if len(key) > maxIdempotencyKeyLength {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("'idempotencyKey' exceeds %d characters", maxIdempotencyKeyLength))
			return
		}
	}

	// Requests without a key keep their original direct-execution behavior so
	// existing callers are unaffected — except during a drain, when no new BMC
	// work may start.
	insecure := s.svc.Insecure || isInsecureRequest(r)
	if key == "" {
		if s.idem.Draining() {
			writeError(w, http.StatusServiceUnavailable,
				"the magellan daemon is shutting down and no longer accepts new power write requests; retry against a healthy instance")
			return
		}
		status, body := s.executePowerAction(r.Context(), req, insecure)
		writeJSONBytes(w, status, body)
		return
	}

	fp := idempotency.Fingerprint(req.BMC, req.System, req.Operation, req.ResetType, req.Wait)
	lease, rec, err := s.idem.Acquire(r.Context(), key, fp)
	if err != nil {
		switch {
		case errors.Is(err, idempotency.ErrConflict):
			writeError(w, http.StatusConflict, err.Error())
		case errors.Is(err, idempotency.ErrDraining):
			writeError(w, http.StatusServiceUnavailable, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}

	w.Header().Set("Idempotency-Key", key)

	if lease != nil {
		// Leader: this request owns the single BMC action for the key. Its
		// terminal response is recorded before it is returned, so any waiter or
		// retry observes exactly what the first caller saw.
		status, body := s.executePowerAction(r.Context(), req, insecure)
		if ferr := lease.Complete(status, body); ferr != nil {
			// The record is the source of truth for every future replay; if it
			// cannot be persisted the caller must not believe the action was
			// idempotent. Fail loudly instead of returning a bare success.
			log.Error().Err(ferr).Str("idempotency_key", key).Msg("failed to persist idempotency result")
			writeError(w, http.StatusInternalServerError, "power action completed but its result could not be recorded: "+ferr.Error())
			return
		}
		writeJSONBytes(w, status, body)
		return
	}

	// Follower: the key already exists with a matching fingerprint.
	switch rec.Status {
	case idempotency.StatusCompleted:
		w.Header().Set("Idempotency-Replay", "true")
		writeJSONBytes(w, rec.StatusCode, rec.Response)
	default:
		// The leader is still executing: wait for its terminal result instead
		// of issuing a parallel BMC action.
		final, werr := s.idem.Wait(r.Context(), key)
		if werr != nil {
			writeError(w, http.StatusRequestTimeout,
				"a request with idempotency key "+key+" is still in flight; the BMC action was issued only once and its result is not yet available: "+werr.Error())
			return
		}
		w.Header().Set("Idempotency-Replay", "true")
		writeJSONBytes(w, final.StatusCode, final.Response)
	}
}

// writeJSONBytes writes a pre-marshaled JSON body using exactly the wire format
// of writeJSON (application/json, one trailing newline). Both the leader path
// and replay paths go through it, so a repeated idempotent request receives the
// first response byte-for-byte.
func writeJSONBytes(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
	_, _ = w.Write([]byte("\n"))
}

// executePowerAction runs one power request against the BMC and returns the
// terminal HTTP status code and JSON body. It contains no idempotency logic so
// the same execution path serves keyed and keyless requests. An unconfirmable
// outcome is reported as 202 with an explicit status field, never as a definite
// success or failure.
func (s *Server) executePowerAction(ctx context.Context, req powerActionRequest, insecure bool) (int, []byte) {
	// Raw reset type: passed through unresolved; confirmation is not supported
	// because a raw reset has no vendor-neutral target state.
	if req.ResetType != "" {
		if req.Wait {
			return powerErrorResponse(http.StatusBadRequest, "'wait' is only supported with 'operation', not raw 'resetType'")
		}
		if _, err := s.svc.Reset(ctx, req.BMC, req.System, schemas.ResetType(req.ResetType), insecure); err != nil {
			return powerErrorResponse(http.StatusBadGateway, err.Error())
		}
		return jsonResponse(http.StatusAccepted, map[string]any{"issued": true, "resetType": req.ResetType})
	}

	// Vendor-neutral operation.
	op := bmc.Operation(req.Operation)
	if !bmc.KnownOperation(op) {
		return powerErrorResponse(http.StatusBadRequest, "unknown operation; known: "+operationsList())
	}

	if req.Wait {
		opts := bmc.DefaultTransitionOptions()
		if req.TimeoutSeconds > 0 {
			opts.Timeout = time.Duration(req.TimeoutSeconds) * time.Second
		}
		res, err := s.svc.PowerTransition(ctx, req.BMC, req.System, op, opts, insecure)
		if err != nil {
			return powerServiceErrorResponse(err)
		}
		status := http.StatusOK
		if !res.Confirmed() {
			// Issued but not confirmed (timed-out / unconfirmable): 202 conveys
			// "accepted, outcome not (yet) confirmed" rather than pretending.
			status = http.StatusAccepted
		}
		return jsonResponse(status, map[string]any{
			"operation":   res.Operation,
			"status":      res.Status,
			"finalState":  res.FinalState,
			"escalated":   res.Escalated,
			"escalatedTo": res.EscalatedTo,
		})
	}

	if _, err := s.svc.ResetOperation(ctx, req.BMC, req.System, op, insecure); err != nil {
		return powerServiceErrorResponse(err)
	}
	return jsonResponse(http.StatusAccepted, map[string]any{"issued": true, "operation": req.Operation})
}

// jsonResponse marshals v into a JSON response body, returning the given
// status. Marshaling failures are converted into a 500 error body.
func jsonResponse(status int, v any) (int, []byte) {
	body, err := json.Marshal(v)
	if err != nil {
		return jsonResponse(http.StatusInternalServerError, errorResponse{Error: "failed to encode response: " + err.Error()})
	}
	return status, body
}

// powerErrorResponse builds a terminal error response body.
func powerErrorResponse(status int, msg string) (int, []byte) {
	return jsonResponse(status, errorResponse{Error: msg})
}

// powerServiceErrorResponse maps service-layer power errors to HTTP status
// codes, distinguishing an unsupported operation (a client/target mismatch)
// from a generic BMC failure.
func powerServiceErrorResponse(err error) (int, []byte) {
	var unsupported *bmc.ErrUnsupportedOperation
	if errors.As(err, &unsupported) {
		return powerErrorResponse(http.StatusUnprocessableEntity, err.Error())
	}
	return powerErrorResponse(http.StatusBadGateway, err.Error())
}

// powerTarget extracts and validates the bmc/system query parameters shared by
// the power read endpoints.
func powerTarget(w http.ResponseWriter, r *http.Request) (bmcURI, systemID string, ok bool) {
	bmcURI = r.URL.Query().Get("bmc")
	systemID = r.URL.Query().Get("system")
	if bmcURI == "" || systemID == "" {
		writeError(w, http.StatusBadRequest, "query parameters 'bmc' and 'system' are required")
		return "", "", false
	}
	return bmcURI, systemID, true
}

// isInsecureRequest checks for insecure override in query param or header.
// Query: ?insecure=true (case-insensitive). Header: X-Magellan-Insecure with
// truthy values (true, 1, t, yes, on), case-insensitive.
func isInsecureRequest(r *http.Request) bool {
	q := r.URL.Query().Get("insecure")
	if truthy(q) {
		return true
	}
	if h := r.Header.Get("X-Magellan-Insecure"); truthy(h) {
		return true
	}
	return false
}

func truthy(v string) bool {
	if v == "" {
		return false
	}
	switch strings.ToLower(v) {
	case "true", "1", "t", "yes", "y", "on":
		return true
	default:
		return false
	}
}

func operationsList() string {
	ops := bmc.Operations()
	parts := make([]string, len(ops))
	for i, op := range ops {
		parts[i] = string(op)
	}
	return joinComma(parts)
}

func joinComma(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += ", "
		}
		out += p
	}
	return out
}

// decodeJSON decodes a JSON request body, writing a 400 on failure. It rejects
// unknown fields so malformed requests fail loudly rather than silently.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

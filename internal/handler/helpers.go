package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"Library-Management-Backend/internal/apperror"
	"Library-Management-Backend/internal/middleware"
	"Library-Management-Backend/internal/validator"
)

// decodeAndValidate reads the request body as JSON into dst, then runs
// struct-tag validation. It's the one place both steps happen, so no
// handler can forget to validate after decoding.
func decodeAndValidate(r *http.Request, dst any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return apperror.Validation("invalid JSON request body", map[string]string{"body": err.Error()})
	}
	return validator.Struct(dst)
}

// decodeOptionalAndValidate is decodeAndValidate for endpoints whose whole
// body is optional (e.g. renew with a default loan period): no body at all
// leaves dst at its zero values and validates fine; an empty JSON object
// does the same; anything present still has to be valid JSON, known
// fields, and pass struct-tag validation.
func decodeOptionalAndValidate(r *http.Request, dst any) error {
	if r.Body == nil || r.ContentLength == 0 {
		return validator.Struct(dst)
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return validator.Struct(dst)
		}
		return apperror.Validation("invalid JSON request body", map[string]string{"body": err.Error()})
	}
	// Reject trailing content (a second JSON value, etc.) rather than
	// silently ignoring it.
	var extra any
	if err := dec.Decode(&extra); err != nil && !errors.Is(err, io.EOF) {
		return apperror.Validation("invalid JSON request body", map[string]string{"body": err.Error()})
	} else if err == nil {
		return apperror.Validation("invalid JSON request body", map[string]string{"body": "multiple JSON values"})
	}
	return validator.Struct(dst)
}

// pathID reads an integer path parameter (Go 1.22+ ServeMux {name} patterns).
func pathID(r *http.Request, name string) (int64, error) {
	raw := r.PathValue(name)
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, apperror.Validation("invalid path parameter", map[string]string{name: "must be a positive integer"})
	}
	return id, nil
}

// pagination reads ?page= and ?pageSize= query params. Out-of-range or
// missing values are left as zero — the service layer clamps them to
// sane defaults, so handlers never need their own clamping logic.
func pagination(r *http.Request) (page, pageSize int) {
	page, _ = strconv.Atoi(r.URL.Query().Get("page"))
	pageSize, _ = strconv.Atoi(r.URL.Query().Get("pageSize"))
	return page, pageSize
}

func requestID(r *http.Request) string {
	id, _ := middleware.RequestIDFromContext(r.Context())
	return id
}

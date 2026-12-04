package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

// transport sends one protocol v2 request and returns the response stream.
// HTTPS: one POST per request. SSH: one session (git-upload-pack) per
// request, so every request is self-contained (stateless-rpc style).
type transport interface {
	// advertise returns the capability advertisement.
	advertise(ctx context.Context) (io.ReadCloser, error)
	// request sends body and returns the response.
	request(ctx context.Context, body []byte) (io.ReadCloser, error)
}

// fetcher speaks protocol v2 over a transport.
type fetcher struct {
	t    transport
	hash hashAlgo
	caps map[string]string // capability -> value
}

// handshake reads the v2 capability advertisement.
func (f *fetcher) handshake(ctx context.Context) error {
	rc, err := f.t.advertise(ctx)
	if err != nil {
		return err
	}
	defer rc.Close()
	pr := newPktReader(rc)
	lines, err := pr.lines()
	if err != nil {
		return fmt.Errorf("git: capability advertisement: %w", err)
	}
	f.caps = map[string]string{}
	v2 := false
	for _, l := range lines {
		if l == "version 2" {
			v2 = true
			continue
		}
		k, v, _ := strings.Cut(l, "=")
		f.caps[k] = v
	}
	if !v2 {
		return errors.New("git: the server does not speak protocol v2")
	}
	if !strings.Contains(" "+f.caps["fetch"]+" ", " filter ") {
		return errors.New("git: the server does not support fetch filters (partial clone)")
	}
	f.hash = sha1Algo
	if f.caps["object-format"] == "sha256" {
		f.hash = sha256Algo
	}
	return nil
}

func (f *fetcher) baseCaps() []string {
	c := []string{"agent=gha-configuration/1"}
	if f.hash.size == 32 {
		c = append(c, "object-format=sha256")
	}
	return c
}

// resolveRef: ref "" = the remote's HEAD; else tries refs/heads/<ref>,
// refs/tags/<ref> (peeled) and the full ref name. Returns the commit id.
func (f *fetcher) resolveRef(ctx context.Context, ref string) (string, error) {
	args := []string{"peel", "symrefs"}
	if ref == "" {
		args = append(args, "ref-prefix HEAD")
	} else {
		for _, p := range []string{"refs/heads/" + ref, "refs/tags/" + ref, ref} {
			args = append(args, "ref-prefix "+p)
		}
	}
	rc, err := f.t.request(ctx, command("ls-refs", f.baseCaps(), args))
	if err != nil {
		return "", err
	}
	defer rc.Close()
	lines, err := newPktReader(rc).lines()
	if err != nil {
		return "", err
	}
	refs := map[string]string{}
	for _, l := range lines {
		parts := strings.Fields(l)
		if len(parts) < 2 {
			continue
		}
		id := parts[0]
		for _, attr := range parts[2:] {
			if p, ok := strings.CutPrefix(attr, "peeled:"); ok {
				id = p
			}
		}
		refs[parts[1]] = id
	}
	for _, name := range candidates(ref) {
		if id, ok := refs[name]; ok {
			return id, nil
		}
	}
	return "", fmt.Errorf("git: ref %q not found", ref)
}

func candidates(ref string) []string {
	if ref == "" {
		return []string{"HEAD"}
	}
	return []string{"refs/heads/" + ref, "refs/tags/" + ref, ref}
}

// fetchObjects asks for wants with depth 1 and filter, returning the
// pack's objects.
func (f *fetcher) fetchObjects(ctx context.Context, wants []string, filter string) (map[string]object, error) {
	args := []string{"no-progress", "deepen 1"}
	if filter != "" {
		args = append(args, "filter "+filter)
	}
	for _, w := range wants {
		args = append(args, "want "+w)
	}
	args = append(args, "done")
	rc, err := f.t.request(ctx, command("fetch", f.baseCaps(), args))
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	pack, err := readFetchResponse(newPktReader(rc))
	if err != nil {
		return nil, err
	}
	return readPack(pack, f.hash)
}

// readFetchResponse skips sections until "packfile" and demultiplexes
// side-band 1 (data); band 3 is a fatal server error, band 2 progress.
func readFetchResponse(pr *pktReader) ([]byte, error) {
	if err := skipToPackfile(pr); err != nil {
		return nil, err
	}
	var pack bytes.Buffer
	for {
		kind, b, err := pr.next()
		if err == io.EOF || kind == pktFlush || kind == pktEnd {
			return pack.Bytes(), nil
		}
		if err != nil {
			return nil, fmt.Errorf("git: fetch response: %w", err)
		}
		if kind != pktData || len(b) == 0 {
			continue
		}
		switch b[0] {
		case 1:
			pack.Write(b[1:])
			if pack.Len() > maxObject*2 {
				return nil, errors.New("git: pack too large")
			}
		case 3:
			return nil, fmt.Errorf("git: server: %s", bytes.TrimSpace(b[1:]))
		}
	}
}

// skipToPackfile reads section lines until the "packfile" header.
func skipToPackfile(pr *pktReader) error {
	for {
		kind, b, err := pr.next()
		if err != nil {
			return fmt.Errorf("git: fetch response: %w", err)
		}
		if kind != pktData {
			continue
		}
		if bytes.HasPrefix(b, []byte("ERR ")) {
			return fmt.Errorf("git: server: %s", bytes.TrimSpace(b[4:]))
		}
		if string(bytes.TrimSpace(b)) == "packfile" {
			return nil
		}
	}
}

// fetchFile: ref -> commit -> trees -> blob at path. Returns the content
// and the commit id. Every object used is verified by id.
func (f *fetcher) fetchFile(ctx context.Context, ref, path string) ([]byte, string, error) {
	if err := f.handshake(ctx); err != nil {
		return nil, "", err
	}
	commit, err := f.resolveRef(ctx, ref)
	if err != nil {
		return nil, "", err
	}
	objs, err := f.fetchObjects(ctx, []string{commit}, "blob:none")
	if err != nil {
		return nil, "", err
	}
	tree, err := commitTreeOf(objs, commit)
	if err != nil {
		return nil, "", err
	}
	blobID, err := walk(objs, tree, path, f.hash)
	if err != nil {
		return nil, "", err
	}
	blobs, err := f.fetchObjects(ctx, []string{blobID}, "")
	if err != nil {
		return nil, "", err
	}
	b, ok := blobs[blobID]
	if !ok || b.typ != objBlob {
		return nil, "", fmt.Errorf("git: blob %s missing from the fetch", short(blobID))
	}
	return b.data, commit, nil
}

// commitTreeOf follows an annotated tag (if the ref was one) to its commit.
func commitTreeOf(objs map[string]object, id string) (string, error) {
	for i := 0; i < 5; i++ {
		o, ok := objs[id]
		if !ok {
			return "", fmt.Errorf("git: commit %s missing from the fetch", short(id))
		}
		switch o.typ {
		case objCommit:
			return commitTree(o.data)
		case objTag:
			t, err := tagTarget(o.data)
			if err != nil {
				return "", err
			}
			id = t
		default:
			return "", fmt.Errorf("git: %s is not a commit", short(id))
		}
	}
	return "", errors.New("git: tag chain too long")
}

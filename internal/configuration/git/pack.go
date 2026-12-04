package git

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// Packfile reader (gitformat-pack): header "PACK", version 2, object count,
// then objects; trailer = hash of everything before it. Supports the object
// types and both delta kinds; every resolved object is verified by
// recomputing its id where the id is known (refs and tree entries), and the
// pack trailer is checked.

const maxObject = 64 << 20 // a config fetch never needs more

type rawEntry struct {
	offset int64
	typ    int    // 1-4, or 6 ofs_delta, 7 ref_delta
	base   int64  // ofs_delta: absolute offset of the base
	baseID string // ref_delta
	data   []byte // inflated (object, or delta instructions)
}

// readPack parses a pack and returns all objects by id.
func readPack(b []byte, h hashAlgo) (map[string]object, error) {
	if len(b) < 12+h.size || string(b[:4]) != "PACK" {
		return nil, errors.New("git: not a packfile")
	}
	if v := binary.BigEndian.Uint32(b[4:8]); v != 2 && v != 3 {
		return nil, fmt.Errorf("git: pack version %d", v)
	}
	if err := checkTrailer(b, h); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(b[8:12])
	body := b[:len(b)-h.size]
	entries := make([]rawEntry, 0, n)
	off := int64(12)
	for i := uint32(0); i < n; i++ {
		e, next, err := readEntry(body, off, h)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
		off = next
	}
	return resolve(entries, h)
}

func checkTrailer(b []byte, h hashAlgo) error {
	body, trailer := b[:len(b)-h.size], b[len(b)-h.size:]
	var sum []byte
	if h.size == 32 {
		s := sha256Sum(body)
		sum = s[:]
	} else {
		s := sha1Sum(body)
		sum = s[:]
	}
	if !bytes.Equal(sum, trailer) {
		return errors.New("git: pack checksum mismatch")
	}
	return nil
}

// readEntry reads one entry header and its zlib data at off.
func readEntry(b []byte, off int64, h hashAlgo) (rawEntry, int64, error) {
	e := rawEntry{offset: off}
	if off >= int64(len(b)) {
		return e, 0, errors.New("git: truncated pack")
	}
	c := b[off]
	off++
	e.typ = int(c>>4) & 7
	size := int64(c & 15)
	for shift := uint(4); c&0x80 != 0; shift += 7 {
		if off >= int64(len(b)) {
			return e, 0, errors.New("git: truncated pack header")
		}
		c = b[off]
		off++
		size |= int64(c&0x7f) << shift
	}
	switch e.typ {
	case 6:
		rel, n, err := ofsDelta(b[off:])
		if err != nil {
			return e, 0, err
		}
		e.base = e.offset - rel
		off += int64(n)
	case 7:
		if off+int64(h.size) > int64(len(b)) {
			return e, 0, errors.New("git: truncated ref_delta")
		}
		e.baseID = hex.EncodeToString(b[off : off+int64(h.size)])
		off += int64(h.size)
	case objCommit, objTree, objBlob, objTag:
	default:
		return e, 0, fmt.Errorf("git: unknown pack object type %d", e.typ)
	}
	if size > maxObject {
		return e, 0, fmt.Errorf("git: object of %d bytes is too large", size)
	}
	data, used, err := inflate(b[off:], size)
	if err != nil {
		return e, 0, err
	}
	e.data = data
	return e, off + used, nil
}

func ofsDelta(b []byte) (int64, int, error) {
	if len(b) == 0 {
		return 0, 0, errors.New("git: truncated ofs_delta")
	}
	i := 0
	c := b[i]
	v := int64(c & 0x7f)
	for c&0x80 != 0 {
		i++
		if i >= len(b) {
			return 0, 0, errors.New("git: truncated ofs_delta")
		}
		c = b[i]
		v = ((v + 1) << 7) | int64(c&0x7f)
	}
	return v, i + 1, nil
}

// inflate decompresses one zlib stream of known output size and reports how
// many input bytes it used.
func inflate(b []byte, size int64) ([]byte, int64, error) {
	cr := &countReader{r: bytes.NewReader(b)}
	br := bufio.NewReaderSize(cr, 1) // zlib needs a ByteReader to not over-read
	z, err := zlib.NewReader(br)
	if err != nil {
		return nil, 0, fmt.Errorf("git: inflate: %w", err)
	}
	out := make([]byte, size)
	if _, err := io.ReadFull(z, out); err != nil {
		return nil, 0, fmt.Errorf("git: inflate: %w", err)
	}
	if _, err := z.Read(make([]byte, 1)); err != io.EOF {
		return nil, 0, errors.New("git: inflate: object longer than its header says")
	}
	return out, cr.n - int64(br.Buffered()), nil
}

type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// resolve applies deltas and returns objects by id.
func resolve(entries []rawEntry, h hashAlgo) (map[string]object, error) {
	byOff := map[int64]*rawEntry{}
	for i := range entries {
		byOff[entries[i].offset] = &entries[i]
	}
	objs := map[string]object{}
	resolved := map[int64]object{}
	var get func(e *rawEntry, depth int) (object, error)
	get = func(e *rawEntry, depth int) (object, error) {
		if o, ok := resolved[e.offset]; ok {
			return o, nil
		}
		if depth > 50 {
			return object{}, errors.New("git: delta chain too long")
		}
		var o object
		switch e.typ {
		case 6, 7:
			base, err := deltaBase(e, byOff, objs, get, depth)
			if err != nil {
				return object{}, err
			}
			data, err := applyDelta(base.data, e.data)
			if err != nil {
				return object{}, err
			}
			o = object{typ: base.typ, data: data}
		default:
			o = object{typ: e.typ, data: e.data}
		}
		resolved[e.offset] = o
		objs[h.id(o.typ, o.data)] = o
		return o, nil
	}
	for i := range entries {
		if _, err := get(&entries[i], 0); err != nil {
			return nil, err
		}
	}
	return objs, nil
}

func deltaBase(e *rawEntry, byOff map[int64]*rawEntry, objs map[string]object,
	get func(*rawEntry, int) (object, error), depth int) (object, error) {
	if e.typ == 6 {
		be, ok := byOff[e.base]
		if !ok {
			return object{}, errors.New("git: ofs_delta base missing")
		}
		return get(be, depth+1)
	}
	if o, ok := objs[e.baseID]; ok {
		return o, nil
	}
	return object{}, fmt.Errorf("git: ref_delta base %s missing (thin pack)", short(e.baseID))
}

// applyDelta: source size, target size, then copy/insert instructions.
func applyDelta(base, delta []byte) ([]byte, error) {
	src, n := varint(delta)
	delta = delta[n:]
	tgt, n := varint(delta)
	delta = delta[n:]
	if src != int64(len(base)) {
		return nil, errors.New("git: delta base size mismatch")
	}
	if tgt > maxObject {
		return nil, errors.New("git: delta target too large")
	}
	out := make([]byte, 0, tgt)
	var err error
	for len(delta) > 0 {
		op := delta[0]
		delta = delta[1:]
		if op&0x80 == 0 {
			out, delta, err = deltaInsert(out, delta, op)
		} else {
			out, delta, err = deltaCopy(out, delta, op, base)
		}
		if err != nil {
			return nil, err
		}
	}
	if int64(len(out)) != tgt {
		return nil, errors.New("git: delta result size mismatch")
	}
	return out, nil
}

func deltaInsert(out, delta []byte, op byte) ([]byte, []byte, error) {
	if op == 0 || int(op) > len(delta) {
		return nil, nil, errors.New("git: bad delta insert")
	}
	return append(out, delta[:op]...), delta[op:], nil
}

// deltaCopy: op bits 0-3 select offset bytes, 4-6 size bytes.
func deltaCopy(out, delta []byte, op byte, base []byte) ([]byte, []byte, error) {
	off, delta, err := deltaField(delta, op, 0, 4)
	if err != nil {
		return nil, nil, err
	}
	size, delta, err := deltaField(delta, op>>4, 0, 3)
	if err != nil {
		return nil, nil, err
	}
	if size == 0 {
		size = 0x10000
	}
	if off+size > int64(len(base)) {
		return nil, nil, errors.New("git: delta copy out of range")
	}
	return append(out, base[off:off+size]...), delta, nil
}

// deltaField reads the little-endian bytes selected by the low n bits of mask.
func deltaField(delta []byte, mask byte, v int64, n int) (int64, []byte, error) {
	for i := 0; i < n; i++ {
		if mask&(1<<i) == 0 {
			continue
		}
		if len(delta) == 0 {
			return 0, nil, errors.New("git: truncated delta copy")
		}
		v |= int64(delta[0]) << (8 * i)
		delta = delta[1:]
	}
	return v, delta, nil
}

func varint(b []byte) (int64, int) {
	var v int64
	for i := 0; i < len(b) && i < 10; i++ {
		v |= int64(b[i]&0x7f) << (7 * i)
		if b[i]&0x80 == 0 {
			return v, i + 1
		}
	}
	return v, len(b)
}

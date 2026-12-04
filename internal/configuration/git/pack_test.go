package git

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"encoding/hex"
	"io"
	"strings"
	"testing"
)

// buildPack makes a pack from entries (type, payload) with optional
// ofs_delta entries; returns it with a correct trailer.
type pe struct {
	typ   int
	data  []byte
	ofsTo int // for type 6: index of the base entry
}

func buildPack(t *testing.T, h hashAlgo, entries []pe) []byte {
	t.Helper()
	var b bytes.Buffer
	b.WriteString("PACK")
	_ = binary.Write(&b, binary.BigEndian, uint32(2))
	_ = binary.Write(&b, binary.BigEndian, uint32(len(entries)))
	offs := make([]int, len(entries))
	for i, e := range entries {
		offs[i] = b.Len()
		size := len(e.data)
		c := byte(e.typ<<4) | byte(size&15)
		size >>= 4
		for size > 0 {
			b.WriteByte(c | 0x80)
			c = byte(size & 0x7f)
			size >>= 7
		}
		b.WriteByte(c)
		if e.typ == 6 {
			b.Write(encOfs(int64(offs[i] - offs[e.ofsTo])))
		}
		var z bytes.Buffer
		w := zlib.NewWriter(&z)
		w.Write(e.data)
		w.Close()
		b.Write(z.Bytes())
	}
	body := b.Bytes()
	if h.size == 32 {
		s := sha256Sum(body)
		return append(body, s[:]...)
	}
	s := sha1Sum(body)
	return append(body, s[:]...)
}

func encOfs(v int64) []byte {
	out := []byte{byte(v & 0x7f)}
	v >>= 7
	for v > 0 {
		v--
		out = append([]byte{byte(0x80 | (v & 0x7f))}, out...)
		v >>= 7
	}
	return out
}

func delta(base, target []byte) []byte {
	// copy all of base, then insert the rest of target
	var d bytes.Buffer
	d.Write(uvar(len(base)))
	d.Write(uvar(len(target)))
	d.Write([]byte{0x80 | 0x10 | 0x20, byte(len(base) & 0xff), byte(len(base) >> 8)})
	rest := target[len(base):]
	for len(rest) > 0 {
		n := len(rest)
		if n > 127 {
			n = 127
		}
		d.WriteByte(byte(n))
		d.Write(rest[:n])
		rest = rest[n:]
	}
	return d.Bytes()
}

func uvar(n int) []byte {
	var out []byte
	for {
		c := byte(n & 0x7f)
		n >>= 7
		if n > 0 {
			out = append(out, c|0x80)
			continue
		}
		return append(out, c)
	}
}

func TestPackRoundTripWithOfsDelta(t *testing.T) {
	base := []byte(strings.Repeat("base content\n", 50))
	target := append(append([]byte{}, base...), []byte("appended line\n")...)
	for _, h := range []hashAlgo{sha1Algo, sha256Algo} {
		p := buildPack(t, h, []pe{{typ: objBlob, data: base}, {typ: 6, data: delta(base, target), ofsTo: 0}})
		objs, err := readPack(p, h)
		if err != nil {
			t.Fatal(h.name, err)
		}
		if o, ok := objs[h.id(objBlob, target)]; !ok || !bytes.Equal(o.data, target) {
			t.Fatalf("%s: delta target missing or wrong", h.name)
		}
	}
}

func TestPackRejectsCorruption(t *testing.T) {
	good := buildPack(t, sha1Algo, []pe{{typ: objBlob, data: []byte("hello")}})
	flip := append([]byte{}, good...)
	flip[len(flip)-25] ^= 0xff // inside the body: trailer no longer matches
	cases := map[string][]byte{
		"not a pack":   []byte("NOPE00000000000000000000000000000000"),
		"checksum":     flip,
		"truncated":    good[:15],
		"bad version":  withVersion(good, 9),
		"unknown type": buildPack(t, sha1Algo, []pe{{typ: 5, data: []byte("x")}}),
	}
	for name, p := range cases {
		if _, err := readPack(p, sha1Algo); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func withVersion(p []byte, v uint32) []byte {
	q := append([]byte{}, p...)
	binary.BigEndian.PutUint32(q[4:8], v)
	body := q[:len(q)-20]
	s := sha1Sum(body)
	return append(body, s[:]...)
}

func TestApplyDeltaRejectsBadInput(t *testing.T) {
	base := []byte("0123456789")
	bad := map[string][]byte{
		"base size":   append(uvar(5), uvar(10)...),
		"copy range":  append(append(uvar(10), uvar(20)...), 0x80|0x01|0x10, 5, 20),
		"insert past": append(append(uvar(10), uvar(5)...), 9, 'a'),
		"zero op":     append(append(uvar(10), uvar(1)...), 0),
		"short":       append(append(uvar(10), uvar(5)...), 3, 'a', 'b', 'c'),
	}
	for name, d := range bad {
		if _, err := applyDelta(base, d); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestTreeAndCommitParsing(t *testing.T) {
	h := sha1Algo
	blobID := h.id(objBlob, []byte("x"))
	raw, _ := hex.DecodeString(blobID)
	sub := append([]byte("100644 f.yaml\x00"), raw...)
	subID := h.id(objTree, sub)
	rawSub, _ := hex.DecodeString(subID)
	root := append([]byte("40000 dir\x00"), rawSub...)
	link := append([]byte("120000 link\x00"), raw...)
	root = append(root, link...)
	rootID := h.id(objTree, root)
	objs := map[string]object{rootID: {objTree, root}, subID: {objTree, sub}}
	if id, err := walk(objs, rootID, "dir/f.yaml", h); err != nil || id != blobID {
		t.Fatal(id, err)
	}
	if _, err := walk(objs, rootID, "link", h); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatal("symlink must be refused", err)
	}
	if _, _, err := treeEntry([]byte("garbage"), "x", h); err == nil {
		t.Fatal("malformed tree accepted")
	}
	if _, err := commitTree([]byte("parent x\n")); err == nil {
		t.Fatal("commit without tree")
	}
	if _, err := tagTarget([]byte("type commit\n")); err == nil {
		t.Fatal("tag without object")
	}
	if _, err := commitTreeOf(map[string]object{"a": {objBlob, nil}}, "a"); err == nil {
		t.Fatal("blob as commit")
	}
}

func TestPktLines(t *testing.T) {
	var b bytes.Buffer
	b.Write(pktLine("version 2\n"))
	b.Write(pktLine("fetch=shallow filter\n"))
	b.Write(flush())
	pr := newPktReader(&b)
	lines, err := pr.lines()
	if err != nil || len(lines) != 2 || lines[1] != "fetch=shallow filter" {
		t.Fatal(lines, err)
	}
	for _, bad := range []string{"zzzz", "0003", "00ff" + "short"} {
		pr := newPktReader(strings.NewReader(bad))
		if _, _, err := pr.next(); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	pr = newPktReader(io.MultiReader(bytes.NewReader(pktLine("ERR access denied\n"))))
	if _, err := pr.lines(); err == nil || !strings.Contains(err.Error(), "access denied") {
		t.Fatal("ERR line", err)
	}
	if got := string(command("ls-refs", []string{"agent=x"}, []string{"peel"})); !strings.HasPrefix(got, "0014command=ls-refs\n") || !strings.HasSuffix(got, "0000") {
		t.Fatal(got)
	}
}

func TestFetchResponseSideband(t *testing.T) {
	var b bytes.Buffer
	b.Write(pktLine("acknowledgments\n"))
	b.Write(pktLine("ready\n"))
	b.Write(delim())
	b.Write(pktLine("packfile\n"))
	b.Write(pktLine("\x02progress"))
	b.Write(pktLine("\x01PACKDATA"))
	b.Write(flush())
	got, err := readFetchResponse(newPktReader(&b))
	if err != nil || string(got) != "PACKDATA" {
		t.Fatal(string(got), err)
	}
	b.Reset()
	b.Write(pktLine("packfile\n"))
	b.Write(pktLine("\x03fatal: bad object"))
	if _, err := readFetchResponse(newPktReader(&b)); err == nil || !strings.Contains(err.Error(), "bad object") {
		t.Fatal("band 3", err)
	}
}

func TestSourceSettingsAndName(t *testing.T) {
	if _, err := FromSettings(map[string]any{"url": "https://h/r"}); err == nil {
		t.Fatal("path required")
	}
	if _, err := FromSettings(map[string]any{"url": "ftp://h/r", "path": "x"}); err == nil {
		t.Fatal("bad scheme")
	}
	if _, err := FromSettings(map[string]any{"url": "https://h/r", "path": "x", "secretFile": "/nonexistent"}); err == nil {
		t.Fatal("missing secretFile")
	}
	s, _ := FromSettings(map[string]any{"url": "https://u:pw@GitHub.com/o/r.git", "path": "a.yaml"})
	if s.Name() != "git:https://u@github.com/o/r.git@HEAD:a.yaml" || strings.Contains(s.Name(), "pw") {
		t.Fatal(s.Name())
	}
	if httpBase("https://u:pw@github.com/o/r") != "https://github.com/o/r" {
		t.Fatal(httpBase("https://u:pw@github.com/o/r"))
	}
	s.Secret = "tok"
	if e := s.scrub(io.EOF); e != io.EOF {
		t.Fatal("scrub changed an error without the secret")
	}
	if e := s.scrub(errString("bad tok here")); strings.Contains(e.Error(), "tok") {
		t.Fatal("scrub", e)
	}
}

type errString string

func (e errString) Error() string { return string(e) }

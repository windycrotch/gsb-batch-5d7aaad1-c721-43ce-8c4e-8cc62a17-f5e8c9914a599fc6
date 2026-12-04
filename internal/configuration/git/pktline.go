// Package git fetches one file from a git repository over the smart
// protocol v2, without a git binary or a git library (rfc CFG-001 §5):
// ls-refs to resolve the ref, a shallow blob-less fetch for the commit and
// its trees, a walk to the path, then a fetch of that one blob. Every
// object is verified against its id. Transports: HTTPS and SSH.
package git

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
)

// pkt-line framing (gitprotocol-common): 4 hex digits of length including
// themselves, then the payload. Special: 0000 flush, 0001 delimiter,
// 0002 response-end.
const (
	pktFlush = iota
	pktDelim
	pktEnd
	pktData
)

const maxPkt = 65520

func pktLine(s string) []byte {
	return []byte(fmt.Sprintf("%04x%s", len(s)+4, s))
}

func flush() []byte { return []byte("0000") }
func delim() []byte { return []byte("0001") }

// pktReader reads pkt-lines.
type pktReader struct{ r *bufio.Reader }

func newPktReader(r io.Reader) *pktReader { return &pktReader{r: bufio.NewReaderSize(r, maxPkt)} }

// next returns the kind and payload of the next pkt-line.
func (p *pktReader) next() (int, []byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(p.r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n, err := strconv.ParseUint(string(hdr[:]), 16, 16)
	if err != nil {
		return 0, nil, fmt.Errorf("git: bad pkt-line header %q", hdr[:])
	}
	switch n {
	case 0:
		return pktFlush, nil, nil
	case 1:
		return pktDelim, nil, nil
	case 2:
		return pktEnd, nil, nil
	case 3:
		return 0, nil, errors.New("git: bad pkt-line length 3")
	}
	buf := make([]byte, n-4)
	if _, err := io.ReadFull(p.r, buf); err != nil {
		return 0, nil, err
	}
	return pktData, buf, nil
}

// lines reads data lines until a flush (or end), trimming "\n".
func (p *pktReader) lines() ([]string, error) {
	var out []string
	for {
		kind, b, err := p.next()
		if err != nil {
			return out, err
		}
		if kind != pktData {
			return out, nil
		}
		if bytes.HasPrefix(b, []byte("ERR ")) {
			return out, fmt.Errorf("git: server: %s", bytes.TrimSpace(b[4:]))
		}
		out = append(out, string(bytes.TrimSuffix(b, []byte("\n"))))
	}
}

// command builds a protocol v2 request: command, capabilities, delimiter,
// arguments, flush.
func command(cmd string, caps, args []string) []byte {
	var b bytes.Buffer
	b.Write(pktLine("command=" + cmd + "\n"))
	for _, c := range caps {
		b.Write(pktLine(c + "\n"))
	}
	b.Write(delim())
	for _, a := range args {
		b.Write(pktLine(a + "\n"))
	}
	b.Write(flush())
	return b.Bytes()
}

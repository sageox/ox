package claudesource

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"

	"github.com/sageox/ox/pkg/adapterprotocol"
)

// titleScanChunk is how far back one step of LastTitle reads. Claude Code
// rewrites its ai-title record between nearly every tool call, so the newest
// one before a boundary is usually within the first step.
const titleScanChunk = 64 << 10

// maxTitleRecord bounds an ai-title record LastTitle will hold whole: a title
// at the adapter bound, every byte JSON-escaped (\u00XX is six bytes), plus the
// record's other fields. A longer record cannot carry a title the adapter would
// send, so LastTitle skips it without buffering it (an image line runs to MiB).
const maxTitleRecord = 6*adapterprotocol.MaxRawTitleBytes + 1024

var aiTitleMarker = []byte(`"ai-title"`)

// LastTitle returns the newest title Claude Code had given the session in the
// transcript's first end bytes: the last complete ai-title record there whose
// title an adapter would send (adapterprotocol.RawTitle), or "" when there is
// none. A record still being written at end is not complete, so not counted.
func LastTitle(path string, end int64) (string, error) {
	if end <= 0 {
		return "", nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open claude transcript: %w", err)
	}
	defer func() { _ = f.Close() }() // read-only

	var carry []byte   // the end of a record whose start lies before pos
	oversized := false // that record is too long to be a title: carry dropped
	skip := false      // the record found next ends at end without a newline
	for pos, first := end, true; pos > 0; first = false {
		n := min(int64(titleScanChunk), pos)
		pos -= n
		buf := make([]byte, n)
		if _, err := f.ReadAt(buf, pos); err != nil {
			return "", fmt.Errorf("read claude transcript: %w", err)
		}
		if !oversized {
			buf = append(buf, carry...)
		}
		if first {
			if buf[len(buf)-1] == '\n' {
				buf = buf[:len(buf)-1]
			} else {
				skip = true
			}
		}
		for {
			i := bytes.LastIndexByte(buf, '\n')
			if i < 0 {
				break
			}
			record := buf[i+1:]
			buf = buf[:i]
			if skip || oversized {
				skip, oversized = false, false
				continue
			}
			if title, ok := aiTitle(record); ok {
				return title, nil
			}
		}
		carry = nil
		if !oversized {
			carry = buf
			if len(carry) > maxTitleRecord {
				carry, oversized = nil, true
			}
		}
	}
	// carry is now the transcript's first record, whole
	if !skip && !oversized {
		if title, ok := aiTitle(carry); ok {
			return title, nil
		}
	}
	return "", nil
}

// aiTitle reads record as an ai-title record and returns its title as an
// adapter sends it. A blank or overlong one is not a title the adapter sends,
// so the one before it stays in effect.
func aiTitle(record []byte) (string, bool) {
	if !bytes.Contains(record, aiTitleMarker) {
		return "", false
	}
	var rec struct {
		Type    string `json:"type"`
		AITitle string `json:"aiTitle"`
	}
	if json.Unmarshal(record, &rec) != nil || rec.Type != "ai-title" {
		return "", false
	}
	return adapterprotocol.RawTitle(rec.AITitle)
}

package attestpublication

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"io"
	"regexp"
)

// A screenshot's pixel data is deflate output, effectively random bytes. At
// full-HD sizes a run's screenshots routinely contain short ASCII runs such as
// `keY=` that a text rule reads as an assignment, so scanning them refused clean
// runs at random. A credential can be in pixels only as rendered glyphs, which
// no byte rule reads, compressed or not, so compressed bytes are skipped. Every
// place a PNG carries text is still scanned: each chunk's readable bytes,
// compressed text inflated, and anything appended after IEND.
var (
	pngEntry     = regexp.MustCompile(`(?i)\.png$`)
	pngSignature = []byte("\x89PNG\r\n\x1a\n")
)

// Bound inflated text per image. A screenshot's metadata is a few hundred bytes;
// a larger decode is refused rather than scanned partially.
const maxPNGTextScanBytes = 8 << 20

var errPNGText = errors.New("secret scan: PNG text chunk cannot be read in full")

// pngSecretScanContent returns the bytes of a .png entry the secret guard must
// read. Content that does not parse as PNG chunks is returned whole, so a
// misnamed or truncated file is scanned exactly as before.
func pngSecretScanContent(raw []byte) ([]byte, error) {
	if !bytes.HasPrefix(raw, pngSignature) {
		return raw, nil
	}
	var scan bytes.Buffer
	budget := maxPNGTextScanBytes
	rest := raw[len(pngSignature):]
	for len(rest) > 0 {
		// length, type, data, CRC
		if len(rest) < 12 {
			return raw, nil
		}
		size := binary.BigEndian.Uint32(rest[:4])
		if uint64(size) > uint64(len(rest)-12) {
			return raw, nil
		}
		kind := string(rest[4:8])
		data := rest[8 : 8+size]
		rest = rest[12+size:]
		readable, err := pngChunkText(kind, data, &budget)
		if err != nil {
			return nil, err
		}
		scan.Write(readable)
		scan.WriteByte('\n')
		if kind == "IEND" {
			scan.Write(rest)
			break
		}
	}
	return scan.Bytes(), nil
}

// pngChunkText returns the bytes of one chunk a reader could see as text.
func pngChunkText(kind string, data []byte, budget *int) ([]byte, error) {
	switch kind {
	case "IDAT", "fdAT": // image and animation frame data: compressed pixels
		return nil, nil
	case "zTXt": // keyword\0, method, zlib text
		keyword := bytes.IndexByte(data, 0)
		if keyword < 0 || keyword+2 > len(data) {
			return nil, errPNGText
		}
		return inflatedText(data[:keyword+1], data[keyword+2:], budget)
	case "iTXt": // keyword\0, compressed flag, method, language\0, translated keyword\0, text
		keyword := bytes.IndexByte(data, 0)
		if keyword < 0 || keyword+3 > len(data) {
			return nil, errPNGText
		}
		compressed := data[keyword+1] == 1
		header := keyword + 3
		for range 2 {
			end := bytes.IndexByte(data[header:], 0)
			if end < 0 {
				return nil, errPNGText
			}
			header += end + 1
		}
		if !compressed {
			return data, nil
		}
		return inflatedText(data[:header], data[header:], budget)
	}
	return data, nil
}

// inflatedText returns a text chunk's readable header followed by its inflated
// text. Text that cannot be inflated in full fails the publish: a partial scan
// is never treated as clean.
func inflatedText(header, stream []byte, budget *int) ([]byte, error) {
	reader, err := zlib.NewReader(bytes.NewReader(stream))
	if err != nil {
		return nil, errPNGText
	}
	defer reader.Close()
	text, err := io.ReadAll(io.LimitReader(reader, int64(*budget)+1))
	if err != nil || len(text) > *budget {
		return nil, errPNGText
	}
	*budget -= len(text)
	return append(append(append([]byte{}, header...), '\n'), text...), nil
}

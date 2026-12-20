package attestpublication

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"regexp"
	"slices"
)

// A screenshot's pixel data is deflate output, effectively random bytes. At
// full-HD sizes a run's screenshots routinely contain short ASCII runs such as
// `keY=` that a text rule reads as an assignment, so scanning them refused clean
// runs at random. Pixel data is skipped only once it is proven to be pixels: the
// IDAT chunks of a well-formed PNG form one zlib stream that decodes to exactly
// the image IHDR declares, with nothing left over. Every other byte is scanned
// as stored, and compressed text is inflated and scanned too. A file that fails
// the proof is scanned whole.
var (
	pngEntry     = regexp.MustCompile(`(?i)\.png$`)
	pngSignature = []byte("\x89PNG\r\n\x1a\n")
)

const (
	// A screenshot's metadata is a few hundred bytes; a larger text decode is
	// refused rather than scanned partially.
	maxPNGTextScanBytes = 8 << 20
	// Decoded pixels of a 2560x1320 RGBA screenshot are about 13 MiB. A larger
	// image is scanned whole rather than decoded.
	maxPNGPixelBytes = 256 << 20
)

var errPNGText = errors.New("secret scan: PNG text chunk cannot be read in full")

type pngChunk struct {
	kind   string
	data   []byte
	stored []byte // the whole chunk as stored: length, type, data and CRC
}

// pngSecretScanContent returns the bytes of a .png entry the secret guard must
// read.
func pngSecretScanContent(raw []byte) ([]byte, error) {
	chunks, trailer, ok := parsePNG(raw)
	if !ok {
		return raw, nil
	}
	var scan bytes.Buffer
	if pixelsVerified(chunks) {
		// Chunks keep their framing and stay adjacent, so a credential that spans
		// a chunk's type and data reads as it does in the file.
		scan.Write(pngSignature)
		for _, chunk := range chunks {
			if chunk.kind != "IDAT" {
				scan.Write(chunk.stored)
			}
		}
		scan.Write(trailer)
	} else {
		scan.Write(raw)
	}
	budget := maxPNGTextScanBytes
	for _, chunk := range chunks {
		text, err := compressedPNGText(chunk.kind, chunk.data, &budget)
		if err != nil {
			return nil, err
		}
		if text != nil {
			scan.WriteByte('\n')
			scan.Write(text)
		}
	}
	return scan.Bytes(), nil
}

// parsePNG splits a PNG into its chunks through IEND, and returns the bytes
// after it. It reports false for anything but a signature, IHDR first, chunks
// with valid lengths and CRCs, and an IEND.
func parsePNG(raw []byte) ([]pngChunk, []byte, bool) {
	if !bytes.HasPrefix(raw, pngSignature) {
		return nil, nil, false
	}
	var chunks []pngChunk
	rest := raw[len(pngSignature):]
	for len(rest) >= 12 {
		size := binary.BigEndian.Uint32(rest[:4])
		if uint64(size) > uint64(len(rest)-12) {
			return nil, nil, false
		}
		typed := rest[4 : 8+size]
		if crc32.ChecksumIEEE(typed) != binary.BigEndian.Uint32(rest[8+size:12+size]) {
			return nil, nil, false
		}
		chunk := pngChunk{kind: string(rest[4:8]), data: rest[8 : 8+size], stored: rest[:12+size]}
		chunks = append(chunks, chunk)
		rest = rest[12+size:]
		if chunk.kind == "IEND" {
			return chunks, rest, chunks[0].kind == "IHDR" && len(chunks[0].data) == 13
		}
	}
	return nil, nil, false
}

// Bit depths each PNG color type allows, and its samples per pixel.
var pngColorTypes = map[byte]struct {
	depths   []byte
	channels uint64
}{
	0: {[]byte{1, 2, 4, 8, 16}, 1}, // grayscale
	2: {[]byte{8, 16}, 3},          // RGB
	3: {[]byte{1, 2, 4, 8}, 1},     // palette
	4: {[]byte{8, 16}, 2},          // grayscale and alpha
	6: {[]byte{8, 16}, 4},          // RGBA
}

// pixelsVerified reports whether the IDAT chunks are consecutive and inflate,
// checksum included, to exactly the filtered scanlines IHDR declares, with no
// bytes after the stream. Interlaced images are not decoded and are scanned whole.
func pixelsVerified(chunks []pngChunk) bool {
	ihdr := chunks[0].data
	width := uint64(binary.BigEndian.Uint32(ihdr[0:4]))
	height := uint64(binary.BigEndian.Uint32(ihdr[4:8]))
	depth, colorType := ihdr[8], ihdr[9]
	color, known := pngColorTypes[colorType]
	if !known || !slices.Contains(color.depths, depth) || ihdr[10] != 0 || ihdr[11] != 0 || ihdr[12] != 0 {
		return false
	}
	if width == 0 || height == 0 || width > 1<<20 || height > 1<<20 {
		return false
	}
	// each scanline is a filter byte plus its packed samples
	expected := height * (1 + (width*color.channels*uint64(depth)+7)/8)
	if expected > maxPNGPixelBytes {
		return false
	}
	var stream []byte
	first, last := -1, -1
	for i, chunk := range chunks {
		if chunk.kind == "IDAT" {
			if first < 0 {
				first = i
			}
			last = i
			stream = append(stream, chunk.data...)
		}
	}
	if first < 0 {
		return false
	}
	for _, chunk := range chunks[first : last+1] {
		if chunk.kind != "IDAT" {
			return false
		}
	}
	source := bytes.NewReader(stream)
	reader, err := zlib.NewReader(source)
	if err != nil {
		return false
	}
	defer reader.Close()
	decoded, err := io.Copy(io.Discard, io.LimitReader(reader, int64(expected)+1))
	return err == nil && uint64(decoded) == expected && source.Len() == 0
}

// compressedPNGText inflates a zTXt chunk, or an iTXt chunk whose compressed
// flag is set. Other chunks are read as stored and return nil.
func compressedPNGText(kind string, data []byte, budget *int) ([]byte, error) {
	switch kind {
	case "zTXt": // keyword\0, method, zlib text
		keyword := bytes.IndexByte(data, 0)
		if keyword < 0 || keyword+2 > len(data) {
			return nil, errPNGText
		}
		return inflatedText(data[keyword+2:], budget)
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
			return nil, nil
		}
		return inflatedText(data[header:], budget)
	}
	return nil, nil
}

// inflatedText inflates a text chunk's stream. A stream that cannot be inflated
// in full, or that leaves bytes unread in the chunk, fails the publish: a
// partial scan is never treated as clean.
func inflatedText(stream []byte, budget *int) ([]byte, error) {
	source := bytes.NewReader(stream)
	reader, err := zlib.NewReader(source)
	if err != nil {
		return nil, errPNGText
	}
	defer reader.Close()
	text, err := io.ReadAll(io.LimitReader(reader, int64(*budget)+1))
	if err != nil || len(text) > *budget || source.Len() != 0 {
		return nil, errPNGText
	}
	*budget -= len(text)
	return text, nil
}

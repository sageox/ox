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
// the scanlines IHDR declares, with nothing left over. Every other byte is
// scanned as stored, and each text chunk is also scanned as its own document,
// inflated when compressed. A file that fails the proof is scanned whole.
//
// Like rendered glyphs, pixel values are image content: an encoder can store any
// bytes as pixels, and no byte rule reads an image. The guard catches
// credentials that reach evidence by accident; deliberate encoding defeats any
// byte scanner, in an image or not.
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
	crcOK  bool
}

// pngSecretScanContent returns what the secret guard must read for a .png entry:
// the file, or the file without its verified pixel chunks, and each text chunk's
// text as a separate document so structured rules see it whole.
func pngSecretScanContent(raw []byte) ([]byte, [][]byte, error) {
	// Text is read from every chunk the walk reaches, even in a file that fails
	// the structural checks below: a malformed file must not hide compressed text.
	chunks, trailer, ended := walkPNG(raw)
	var texts [][]byte
	budget := maxPNGTextScanBytes
	for _, chunk := range chunks {
		text, err := pngText(chunk.kind, chunk.data, &budget)
		if err != nil {
			return nil, nil, err
		}
		if text != nil {
			texts = append(texts, text)
		}
	}
	if !ended || !wellFormed(chunks) || !pixelsVerified(chunks) {
		return raw, texts, nil
	}
	// Chunks keep their framing and stay adjacent, so a credential that spans a
	// chunk's type and data reads as it does in the file.
	var scan bytes.Buffer
	scan.Write(pngSignature)
	for _, chunk := range chunks {
		if chunk.kind != "IDAT" {
			scan.Write(chunk.stored)
		}
	}
	scan.Write(trailer)
	return scan.Bytes(), texts, nil
}

// walkPNG splits a PNG into the chunks its lengths describe, through IEND, and
// returns the bytes after it. ended is false when the file is not a PNG or the
// walk stops before IEND.
func walkPNG(raw []byte) (chunks []pngChunk, trailer []byte, ended bool) {
	if !bytes.HasPrefix(raw, pngSignature) {
		return nil, nil, false
	}
	rest := raw[len(pngSignature):]
	for len(rest) >= 12 {
		declared := uint64(binary.BigEndian.Uint32(rest[:4]))
		if declared > uint64(len(rest)-12) {
			return chunks, nil, false
		}
		size := int(declared)
		chunk := pngChunk{
			kind:   string(rest[4:8]),
			data:   rest[8 : 8+size],
			stored: rest[:12+size],
			crcOK:  crc32.ChecksumIEEE(rest[4:8+size]) == binary.BigEndian.Uint32(rest[8+size:12+size]),
		}
		chunks = append(chunks, chunk)
		rest = rest[12+size:]
		if chunk.kind == "IEND" {
			return chunks, rest, true
		}
	}
	return chunks, nil, false
}

// wellFormed reports one 13-byte IHDR first, valid CRCs, and an empty IEND.
func wellFormed(chunks []pngChunk) bool {
	for i, chunk := range chunks {
		if !chunk.crcOK || (chunk.kind == "IHDR") != (i == 0) {
			return false
		}
	}
	return len(chunks[0].data) == 13 && len(chunks[len(chunks)-1].data) == 0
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
// checksum included, to exactly the scanlines IHDR declares, each starting with
// a valid filter type, with no bytes after the stream. Interlaced images are not
// decoded and are scanned whole.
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
	stride := 1 + (width*color.channels*uint64(depth)+7)/8
	expected := height * stride
	if expected > maxPNGPixelBytes {
		return false
	}
	stream, ok := pixelStream(chunks, colorType == 3)
	if !ok {
		return false
	}
	source := bytes.NewReader(stream)
	reader, err := zlib.NewReader(source)
	if err != nil {
		return false
	}
	defer reader.Close()
	rows := &scanlines{stride: stride}
	_, err = io.Copy(rows, io.LimitReader(reader, int64(expected)+1))
	return err == nil && rows.written == expected && source.Len() == 0
}

// pixelStream joins the IDAT chunks, which must be consecutive, and requires a
// PLTE before them when the image is indexed.
func pixelStream(chunks []pngChunk, indexed bool) ([]byte, bool) {
	var stream []byte
	first, last, palette := -1, -1, false
	for i, chunk := range chunks {
		switch chunk.kind {
		case "PLTE":
			palette = palette || first < 0
		case "IDAT":
			if first < 0 {
				first = i
			} else if last != i-1 {
				return nil, false
			}
			last = i
			stream = append(stream, chunk.data...)
		}
	}
	return stream, first >= 0 && (palette || !indexed)
}

// scanlines counts decoded pixel bytes and checks that each scanline starts with
// one of the five filter types filter method 0 defines.
type scanlines struct {
	stride, written, next uint64
}

var errScanlineFilter = errors.New("invalid scanline filter type")

func (s *scanlines) Write(p []byte) (int, error) {
	end := s.written + uint64(len(p))
	for ; s.next < end; s.next += s.stride {
		if p[s.next-s.written] > 4 {
			return 0, errScanlineFilter
		}
	}
	s.written = end
	return len(p), nil
}

// pngText returns a text chunk's text: tEXt as stored, zTXt and compressed iTXt
// inflated. Other chunks return nil.
func pngText(kind string, data []byte, budget *int) ([]byte, error) {
	keyword := bytes.IndexByte(data, 0)
	switch kind {
	case "tEXt": // keyword\0, text
		if keyword < 0 {
			return data, nil
		}
		return data[keyword+1:], nil
	case "zTXt": // keyword\0, method, zlib text
		if keyword < 0 || keyword+2 > len(data) {
			return nil, errPNGText
		}
		return inflatedText(data[keyword+2:], budget)
	case "iTXt": // keyword\0, compressed flag, method, language\0, translated keyword\0, text
		if keyword < 0 || keyword+3 > len(data) {
			return nil, errPNGText
		}
		flag := data[keyword+1]
		if flag > 1 { // the spec defines only 0 (stored) and 1 (compressed)
			return nil, errPNGText
		}
		compressed := flag == 1
		header := keyword + 3
		for range 2 {
			end := bytes.IndexByte(data[header:], 0)
			if end < 0 {
				return nil, errPNGText
			}
			header += end + 1
		}
		if !compressed {
			return data[header:], nil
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

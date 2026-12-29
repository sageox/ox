package attestpublication

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sageox/ox/internal/secretguard"
)

// Deflate output from a 1920x960 Temporal UI screenshot an Attest run captured.
// It contains `keY=` followed by binary, which the sensitive-env-value rule
// reads as a credential assignment.
const screenshotDeflateBytes = "cdbbfd8b6e74cc1e46d1d6c3b26b65593d003218532c86cf33cff8fff7ff3efffcf3b6424d37dd742a2030180c068351"

const pngCredential = `{"access_token":"k3J9sLq0Zp2Xw8Vn4Tb6Yc1Rm5Hd7FgQ"}`

const screenshotPath = "scenarios/s1/riley/web/019-click.png"

func encodeChunk(kind string, data []byte) []byte {
	var chunk bytes.Buffer
	_ = binary.Write(&chunk, binary.BigEndian, uint32(len(data)))
	chunk.WriteString(kind)
	chunk.Write(data)
	_ = binary.Write(&chunk, binary.BigEndian, crc32.ChecksumIEEE(append([]byte(kind), data...)))
	return chunk.Bytes()
}

func zlibBytes(t *testing.T, level int, data []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w, err := zlib.NewWriterLevel(&out, level)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// The test image is 16x1 8-bit RGB, as Chromium writes screenshots: one
// scanline of a filter byte and 48 sample bytes. A 48x1 indexed image has the
// same scanline length.
const testScanlineBytes = 1 + 16*3

const (
	rgb     = 2
	indexed = 3
)

func testIHDR(width uint32, colorType, interlace byte) []byte {
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], width)
	binary.BigEndian.PutUint32(ihdr[4:], 1)
	ihdr[8], ihdr[9], ihdr[12] = 8, colorType, interlace
	return encodeChunk("IHDR", ihdr)
}

func assemblePNG(ihdr []byte, trailer string, chunks ...[]byte) []byte {
	png := append(append([]byte{}, pngSignature...), ihdr...)
	for _, chunk := range chunks {
		png = append(png, chunk...)
	}
	png = append(png, encodeChunk("IEND", nil)...)
	return append(png, trailer...)
}

func testPNG(trailer string, chunks ...[]byte) []byte {
	return assemblePNG(testIHDR(16, rgb, 0), trailer, chunks...)
}

// screenshotPixels is a valid pixel stream for the test image. Stored without
// compression, its bytes include the real deflate run, so scanned as text the
// stream trips the guard exactly as the screenshot did.
func screenshotPixels(t *testing.T) []byte {
	t.Helper()
	samples, err := hex.DecodeString(screenshotDeflateBytes)
	if err != nil {
		t.Fatal(err)
	}
	stream := zlibBytes(t, zlib.NoCompression, append([]byte{0}, samples...))
	if secretguard.ValidateContent("pixels.bin", stream) == nil {
		t.Fatal("fixture no longer trips the guard as raw bytes; it cannot show the false positive")
	}
	return stream
}

// compressedCredential is a zlib text stream holding a credential. Padded so
// deflate truly compresses it: Go stores a short input verbatim, which would let
// a raw scan find the credential and hide whether the text was inflated.
func compressedCredential(t *testing.T) []byte {
	t.Helper()
	text := strings.Repeat("a screenshot of the workflows page. ", 8) + pngCredential
	stream := zlibBytes(t, zlib.BestCompression, []byte(text))
	if secretguard.ValidateContent("stream.bin", stream) != nil || secretguard.ValidateContent("text.txt", []byte(text)) == nil {
		t.Fatal("fixture must hide the credential when compressed and show it when inflated")
	}
	return stream
}

// publishWithEvidence publishes an export holding one extra evidence file and
// reports whether the archive got past the secret guard to the API.
func publishWithEvidence(t *testing.T, rel string, content []byte) (bool, error) {
	t.Helper()
	export := testExport(t)
	path := filepath.Join(export, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	reached := false
	client := boundaryClient(t, func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		boundaryError(w, http.StatusServiceUnavailable)
	})
	_, err := Publisher{Control: client, Transfer: &fakeMultipart{}, Sleep: func(time.Duration) {}}.PublishExport(context.Background(), "repo_test", export, t.TempDir())
	return reached, err
}

// Failure prevented: a clean, passing run is refused at random because a
// screenshot's compressed pixels happen to spell an assignment, and bigger
// screenshots make it likely on every large run.
func TestScreenshotPixelsNeverReadAsCredentials(t *testing.T) {
	pixels := screenshotPixels(t)
	// Encoders split pixel data across several IDAT chunks.
	half := len(pixels) / 2
	palette := encodeChunk("PLTE", bytes.Repeat([]byte{0x40}, 3*256))
	for name, png := range map[string][]byte{
		"one pixel chunk":        testPNG("", encodeChunk("IDAT", pixels)),
		"split pixel chunk":      testPNG("", encodeChunk("IDAT", pixels[:half]), encodeChunk("IDAT", pixels[half:])),
		"indexed image, palette": assemblePNG(testIHDR(48, indexed, 0), "", palette, encodeChunk("IDAT", pixels)),
	} {
		t.Run(name, func(t *testing.T) {
			reached, err := publishWithEvidence(t, screenshotPath, png)
			var refused *secretguard.RefusedError
			if errors.As(err, &refused) || !reached {
				t.Fatalf("a screenshot's pixel data was read as a credential: reached=%t err=%v", reached, err)
			}
		})
	}
}

// Failure prevented: skipping pixel data opens a place a credential can ride
// out unscanned. Pixel data is skipped only when it decodes to exactly the
// image; every other byte in the file is still read, and anything that is not
// a well-formed PNG is scanned whole.
func TestCredentialsAnywhereElseInAPNGAreRefused(t *testing.T) {
	stream := screenshotPixels(t)
	pixels := encodeChunk("IDAT", stream)
	plainScanline := append([]byte{0}, bytes.Repeat([]byte{0x7f}, testScanlineBytes-1)...)
	cleanPixels := encodeChunk("IDAT", zlibBytes(t, zlib.NoCompression, plainScanline))
	longer := zlibBytes(t, zlib.NoCompression, append(plainScanline, pngCredential...))
	samples, err := hex.DecodeString(screenshotDeflateBytes)
	if err != nil {
		t.Fatal(err)
	}
	shorter := zlibBytes(t, zlib.NoCompression, samples) // one byte short of the scanline
	renamedHeader := testIHDR(16, rgb, 0)
	copy(renamedHeader[4:8], "prVt")
	binary.BigEndian.PutUint32(renamedHeader[21:], crc32.ChecksumIEEE(renamedHeader[4:21]))
	badFilter := zlibBytes(t, zlib.NoCompression, append([]byte{255}, samples...))
	nonEmptyIEND := append(append(append(append([]byte{}, pngSignature...), testIHDR(16, rgb, 0)...), pixels...), encodeChunk("IEND", []byte{0})...)
	badCRC := testPNG("", pixels)
	badCRC[len(pngSignature)+8+13] ^= 0xff // the IHDR chunk's CRC
	iTXtHeader := []byte("Comment\x00\x01\x00en\x00\x00")
	compressed := compressedCredential(t)
	for name, entry := range map[string]struct {
		path    string
		content []byte
	}{
		"plain text chunk":             {screenshotPath, testPNG("", encodeChunk("tEXt", []byte("Comment\x00"+pngCredential)), pixels)},
		"compressed text chunk":        {screenshotPath, testPNG("", encodeChunk("zTXt", append([]byte("Comment\x00\x00"), compressed...)), pixels)},
		"compressed iTXt chunk":        {screenshotPath, testPNG("", encodeChunk("iTXt", append(iTXtHeader, compressed...)), pixels)},
		"uncompressed iTXt chunk":      {screenshotPath, testPNG("", encodeChunk("iTXt", []byte("Comment\x00\x00\x00en\x00\x00"+pngCredential)), pixels)},
		"private chunk":                {screenshotPath, testPNG("", encodeChunk("prVt", []byte(pngCredential)), pixels)},
		"spanning chunk type and data": {screenshotPath, testPNG("", encodeChunk("paSs", []byte("word=RoseQuartz23!\n")), pixels)},
		"compressed text, interlaced":  {screenshotPath, assemblePNG(testIHDR(16, rgb, 1), "", encodeChunk("zTXt", append([]byte("Comment\x00\x00"), compressed...)), cleanPixels)},
		"compressed text, second IHDR": {screenshotPath, testPNG("", encodeChunk("zTXt", append([]byte("Comment\x00\x00"), compressed...)), testIHDR(16, rgb, 0), cleanPixels)},
		"compressed text, IEND data":   {screenshotPath, append(append(append(append(append([]byte{}, pngSignature...), testIHDR(16, rgb, 0)...), encodeChunk("zTXt", append([]byte("Comment\x00\x00"), compressed...))...), cleanPixels...), encodeChunk("IEND", []byte{0})...)},
		"compressed text, cut short":   {screenshotPath, append(append(append(append([]byte{}, pngSignature...), testIHDR(16, rgb, 0)...), encodeChunk("zTXt", append([]byte("Comment\x00\x00"), compressed...))...), "\x00\x00\x10\x00IDAT"...)},
		"JSON-escaped text chunk":      {screenshotPath, testPNG("", encodeChunk("tEXt", []byte("Comment\x00"+`{"access_token":"\u006b3J9sLq0Zp2Xw8Vn4Tb6Yc1Rm5Hd7FgQ"}`)), pixels)},
		"bytes after IEND":             {screenshotPath, testPNG(pngCredential, pixels)},
		"pixel chunk that is not zlib": {screenshotPath, testPNG("", encodeChunk("IDAT", []byte(pngCredential)))},
		"bytes after the pixel stream": {screenshotPath, testPNG("", encodeChunk("IDAT", append(append([]byte{}, stream...), pngCredential...)))},
		"pixel stream past the image":  {screenshotPath, testPNG("", encodeChunk("IDAT", longer))},
		"pixel stream short of image":  {screenshotPath, testPNG("", encodeChunk("IDAT", shorter))},
		"header chunk not named IHDR":  {screenshotPath, assemblePNG(renamedHeader, "", pixels)},
		"pixel chunks not consecutive": {screenshotPath, testPNG("", encodeChunk("IDAT", stream[:2]), encodeChunk("tEXt", []byte("Comment\x00")), encodeChunk("IDAT", stream[2:]))},
		"pixel chunk with no IHDR":     {screenshotPath, append(append(append([]byte{}, pngSignature...), encodeChunk("IDAT", []byte(pngCredential))...), encodeChunk("IEND", nil)...)},
		"interlaced image":             {screenshotPath, assemblePNG(testIHDR(16, rgb, 1), "", pixels)},
		"invalid scanline filter":      {screenshotPath, testPNG("", encodeChunk("IDAT", badFilter))},
		"second IHDR":                  {screenshotPath, testPNG("", testIHDR(16, rgb, 0), pixels)},
		"IEND with data":               {screenshotPath, nonEmptyIEND},
		"indexed image without PLTE":   {screenshotPath, assemblePNG(testIHDR(48, indexed, 0), "", pixels)},
		"chunk with a bad CRC":         {screenshotPath, badCRC},
		"chunk length past the end":    {screenshotPath, append(append([]byte{}, pngSignature...), append([]byte("\x00\x00\x10\x00IDAT"), pngCredential...)...)},
		"PNG bytes not named .png":     {"scenarios/s1/riley/web/019-click.bin", testPNG("", pixels)},
		"PNG bytes in a text file":     {"report/notes.txt", testPNG("", pixels)},
	} {
		t.Run(name, func(t *testing.T) {
			reached, err := publishWithEvidence(t, entry.path, entry.content)
			var refused *secretguard.RefusedError
			if !errors.As(err, &refused) || reached {
				t.Fatalf("got reached=%t err=%v, want secret guard refusal before the API", reached, err)
			}
		})
	}
}

// Failure prevented: compressed text that cannot be read in full is treated as
// clean, so a credential behind a corrupt stream, or after the stream inside
// the chunk, ships.
func TestUnreadablePNGTextFailsClosed(t *testing.T) {
	pixels := encodeChunk("IDAT", screenshotPixels(t))
	stream := zlibBytes(t, zlib.DefaultCompression, []byte(pngCredential))
	clean := zlibBytes(t, zlib.DefaultCompression, []byte("a screenshot"))
	for name, chunk := range map[string][]byte{
		"corrupt stream":          encodeChunk("zTXt", append([]byte("Comment\x00\x00"), stream[:len(stream)-6]...)),
		"bytes after the stream":  encodeChunk("zTXt", append(append([]byte("Comment\x00\x00"), clean...), pngCredential...)),
		"iTXt bytes after stream": encodeChunk("iTXt", append(append([]byte("Comment\x00\x01\x00en\x00\x00"), clean...), pngCredential...)),
		"no keyword end":          encodeChunk("zTXt", []byte("Comment")),
		"iTXt missing fields":     encodeChunk("iTXt", []byte("Comment\x00\x01\x00en")),
		"iTXt unknown flag":       encodeChunk("iTXt", append([]byte("Comment\x00\x02\x00en\x00\x00"), stream...)),
	} {
		t.Run(name, func(t *testing.T) {
			reached, err := publishWithEvidence(t, screenshotPath, testPNG("", chunk, pixels))
			if !errors.Is(err, errPNGText) || reached {
				t.Fatalf("got reached=%t err=%v, want an unreadable-text refusal before the API", reached, err)
			}
		})
	}
	t.Run("over the inflate budget", func(t *testing.T) {
		big := zlibBytes(t, zlib.DefaultCompression, bytes.Repeat([]byte{'a'}, maxPNGTextScanBytes+1))
		_, _, err := pngSecretScanContent(testPNG("", encodeChunk("zTXt", append([]byte("Comment\x00\x00"), big...)), pixels))
		if !errors.Is(err, errPNGText) {
			t.Fatalf("got %v, want an unreadable-text refusal", err)
		}
	})
}

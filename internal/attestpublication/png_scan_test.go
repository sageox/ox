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
	"testing"

	"github.com/sageox/ox/internal/secretguard"
)

// Deflate output from a 1920x960 Temporal UI screenshot an Attest run captured.
// It contains `keY=` followed by binary, which the sensitive-env-value rule
// reads as a credential assignment.
const screenshotPixelsReadAsCredential = "cdbbfd8b6e74cc1e46d1d6c3b26b65593d003218532c86cf33cff8fff7ff3efffcf3b6424d37dd742a2030180c068351"

const pngCredential = `{"access_token":"k3J9sLq0Zp2Xw8Vn4Tb6Yc1Rm5Hd7FgQ"}`

func pngChunk(kind string, data []byte) []byte {
	var chunk bytes.Buffer
	_ = binary.Write(&chunk, binary.BigEndian, uint32(len(data)))
	chunk.WriteString(kind)
	chunk.Write(data)
	_ = binary.Write(&chunk, binary.BigEndian, crc32.ChecksumIEEE(append([]byte(kind), data...)))
	return chunk.Bytes()
}

func zlibBytes(t *testing.T, text string) []byte {
	t.Helper()
	var out bytes.Buffer
	w := zlib.NewWriter(&out)
	if _, err := w.Write([]byte(text)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// testPNG assembles a PNG from chunks between the header and IEND, then appends
// trailer after IEND.
func testPNG(t *testing.T, trailer string, chunks ...[]byte) []byte {
	t.Helper()
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], 1920)
	binary.BigEndian.PutUint32(ihdr[4:], 960)
	ihdr[8], ihdr[9] = 8, 6 // 8-bit RGBA, as Chromium writes screenshots
	png := append([]byte{}, pngSignature...)
	png = append(png, pngChunk("IHDR", ihdr)...)
	for _, chunk := range chunks {
		png = append(png, chunk...)
	}
	png = append(png, pngChunk("IEND", nil)...)
	return append(png, trailer...)
}

func screenshotPixels(t *testing.T) []byte {
	t.Helper()
	pixels, err := hex.DecodeString(screenshotPixelsReadAsCredential)
	if err != nil {
		t.Fatal(err)
	}
	if secretguard.ValidateContent("pixels.bin", pixels) == nil {
		t.Fatal("fixture no longer trips the guard as raw bytes; it cannot show the false positive")
	}
	return pixels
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
	_, err := Publisher{Control: client, Transfer: &fakeMultipart{}}.PublishExport(context.Background(), "repo_test", export, t.TempDir())
	return reached, err
}

const screenshotPath = "scenarios/s1/riley/web/019-click.png"

// Failure prevented: a clean, passing run is refused at random because a
// screenshot's compressed pixels happen to spell an assignment, and bigger
// screenshots make it likely on every large run.
func TestScreenshotPixelsNeverReadAsCredentials(t *testing.T) {
	pixels := screenshotPixels(t)
	reached, err := publishWithEvidence(t, screenshotPath, testPNG(t, "", pngChunk("IDAT", pixels)))
	var refused *secretguard.RefusedError
	if errors.As(err, &refused) || !reached {
		t.Fatalf("a screenshot's pixel data was read as a credential: reached=%t err=%v", reached, err)
	}
}

// Failure prevented: skipping pixel data opens a place a credential can ride
// out unscanned. Every other place a PNG holds bytes is still read, and the
// same bytes under any other name are scanned whole.
func TestCredentialsAnywhereElseInAPNGAreRefused(t *testing.T) {
	pixels := pngChunk("IDAT", screenshotPixels(t))
	iTXtHeader := []byte("Comment\x00\x01\x00en\x00\x00")
	for name, entry := range map[string]struct {
		path    string
		content []byte
	}{
		"plain text chunk":         {screenshotPath, testPNG(t, "", pngChunk("tEXt", []byte("Comment\x00"+pngCredential)), pixels)},
		"compressed text chunk":    {screenshotPath, testPNG(t, "", pngChunk("zTXt", append([]byte("Comment\x00\x00"), zlibBytes(t, pngCredential)...)), pixels)},
		"compressed iTXt chunk":    {screenshotPath, testPNG(t, "", pngChunk("iTXt", append(iTXtHeader, zlibBytes(t, pngCredential)...)), pixels)},
		"uncompressed iTXt chunk":  {screenshotPath, testPNG(t, "", pngChunk("iTXt", []byte("Comment\x00\x00\x00en\x00\x00"+pngCredential)), pixels)},
		"private chunk":            {screenshotPath, testPNG(t, "", pngChunk("prVt", []byte(pngCredential)), pixels)},
		"bytes after IEND":         {screenshotPath, testPNG(t, pngCredential, pixels)},
		"pixel chunk past the end": {screenshotPath, append(append([]byte{}, pngSignature...), append([]byte("\x00\x00\x10\x00IDAT"), pngCredential...)...)},
		"PNG bytes not named .png": {"scenarios/s1/riley/web/019-click.bin", testPNG(t, "", pngChunk("IDAT", []byte(pngCredential)))},
		"pixel chunk in a .txt":    {"report/notes.txt", testPNG(t, "", pngChunk("IDAT", []byte(pngCredential)))},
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
// clean, so a credential behind a corrupt or oversized stream ships.
func TestUnreadablePNGTextFailsClosed(t *testing.T) {
	stream := zlibBytes(t, pngCredential)
	for name, chunk := range map[string][]byte{
		"corrupt stream":      pngChunk("zTXt", append([]byte("Comment\x00\x00"), stream[:len(stream)-6]...)),
		"no keyword end":      pngChunk("zTXt", []byte("Comment")),
		"iTXt missing fields": pngChunk("iTXt", []byte("Comment\x00\x01\x00en")),
	} {
		t.Run(name, func(t *testing.T) {
			reached, err := publishWithEvidence(t, screenshotPath, testPNG(t, "", chunk))
			if !errors.Is(err, errPNGText) || reached {
				t.Fatalf("got reached=%t err=%v, want an unreadable-text refusal before the API", reached, err)
			}
		})
	}
	t.Run("over the inflate budget", func(t *testing.T) {
		big := zlibBytes(t, string(bytes.Repeat([]byte{'a'}, maxPNGTextScanBytes+1)))
		_, err := pngSecretScanContent(testPNG(t, "", pngChunk("zTXt", append([]byte("Comment\x00\x00"), big...))))
		if !errors.Is(err, errPNGText) {
			t.Fatalf("got %v, want an unreadable-text refusal", err)
		}
	})
}

package api

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"

	"paperly/internal/service"
	"paperly/internal/storage"
	"paperly/internal/system"
)

// hugePNG builds a PNG whose long edge exceeds storage.MaxImageLongEdge (16384).
func hugePNG(longEdge int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, longEdge, 1))
	for x := 0; x < longEdge; x += 64 {
		img.Set(x, 0, color.RGBA{R: 0x20, G: 0x40, B: 0x60, A: 0xFF})
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// TestAPIRefusesOversizedImage asserts an image whose long edge exceeds
// storage.MaxImageLongEdge is rejected with 400 before transcode.
func TestAPIRefusesOversizedImage(t *testing.T) {
	e := newPaperTestServer(t)
	status, resp := uploadMultipart(t, e, "/api/exams/upload", "huge.png", hugePNG(storage.MaxImageLongEdge+1), nil)
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, float64(CodeValidation), resp["code"])
}

// pngHeaderForSize builds only the PNG header (signature + IHDR) for w x h.
// DecodeConfig accepts it, so a pixel-cap rejection proves the guard ran before
// any full decode.
func pngHeaderForSize(w, h uint32) []byte {
	out := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 2 // RGB
	chunk := make([]byte, 0, 12+len(ihdr))
	chunk = binary.BigEndian.AppendUint32(chunk, uint32(len(ihdr)))
	chunk = append(chunk, "IHDR"...)
	chunk = append(chunk, ihdr...)
	chunk = binary.BigEndian.AppendUint32(chunk, crc32.ChecksumIEEE(chunk[4:]))
	return append(out, chunk...)
}

// TestAPIRefusesExcessivePixelCount covers both upload endpoints: 8000x6000 is
// under the long-edge cap but must be rejected from the header before decode.
func TestAPIRefusesExcessivePixelCount(t *testing.T) {
	for _, path := range []string{"/api/exams/upload", "/api/exams/1/pages/ops"} {
		t.Run(path, func(t *testing.T) {
			e := newPaperTestServer(t)
			fields := map[string]string(nil)
			if strings.Contains(path, "pages/ops") {
				fields = map[string]string{"operations": `{"original_order":[],"delete_page_ids":[],"final_order":["new_0"]}`}
			}
			status, resp := uploadMultipart(t, e, path, "big.png", pngHeaderForSize(8000, 6000), fields)
			require.Equal(t, http.StatusBadRequest, status)
			require.Equal(t, float64(CodeValidation), resp["code"])
		})
	}
}

// TestAPIAllowsWithinLimitImage asserts a normal image still uploads fine with
// the size guard in place.
func TestAPIAllowsWithinLimitImage(t *testing.T) {
	e := newPaperTestServer(t)
	status, _ := uploadMultipart(t, e, "/api/exams/upload", "ok.png", pngDoc("ok"), nil)
	require.Equal(t, http.StatusOK, status)
}

func TestAPIBusyQueueReturns429(t *testing.T) {
	for _, path := range []string{"/api/exams/upload", "/api/exams/1/pages/ops"} {
		t.Run(path, func(t *testing.T) {
			gate := system.NewGate(system.GateConfig{SemSize: 1})
			e := echo.New()
			exams, pages := newFakePaperRepo(), newFakePageRepo()
			svc := service.NewExamService(exams, pages, t.TempDir(), nil).WithTxManager(fakeTxManager{})
			NewExamHandler(svc, gate, nil).RegisterRoutes(e.Group("/api"))
			status, _ := uploadMultipart(t, e, "/api/exams/upload", "a.png", pngDoc("a"), nil)
			require.Equal(t, http.StatusOK, status)
			require.NoError(t, gate.Acquire())
			status, resp := uploadMultipart(t, e, path, "b.png", pngDoc("b"), map[string]string{"operations": `{"final_order":[1,"new_0"]}`})
			require.Equal(t, http.StatusTooManyRequests, status)
			require.Len(t, exams.byID, 1)
			require.Empty(t, pages.enqueued)
			require.Equal(t, float64(CodeTooManyRequests), resp["code"])
			require.ErrorIs(t, gate.Acquire(), system.ErrBusy)
			gate.Release()
		})
	}
}

// deadlineWriter records the read deadline set via http.ResponseController.
type deadlineWriter struct {
	header    http.Header
	deadlines chan time.Time
}

func (w *deadlineWriter) Header() http.Header         { return w.header }
func (w *deadlineWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *deadlineWriter) WriteHeader(int)             {}
func (w *deadlineWriter) SetReadDeadline(t time.Time) error {
	w.deadlines <- t
	return nil
}

// TestUploadRoutesExtendReadDeadlineBeforeQueueWait verifies both upload routes
// set a five-minute read deadline before blocking in the gate.
func TestUploadRoutesExtendReadDeadlineBeforeQueueWait(t *testing.T) {
	for _, path := range []string{"/api/exams/upload", "/api/exams/1/pages/ops"} {
		t.Run(path, func(t *testing.T) {
			gate := system.NewGate(system.GateConfig{SemSize: 1, QueueLen: 1})
			e := echo.New()
			exams, pages := newFakePaperRepo(), newFakePageRepo()
			svc := service.NewExamService(exams, pages, t.TempDir(), nil).WithTxManager(fakeTxManager{})
			NewExamHandler(svc, gate, nil).RegisterRoutes(e.Group("/api"))
			require.NoError(t, gate.Acquire())

			w := &deadlineWriter{header: make(http.Header), deadlines: make(chan time.Time, 1)}
			done := make(chan struct{})
			go func() {
				defer close(done)
				req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(nil))
				e.ServeHTTP(w, req)
			}()

			select {
			case deadline := <-w.deadlines:
				remaining := time.Until(deadline)
				require.Greater(t, remaining, uploadReadTimeout-5*time.Second)
				require.LessOrEqual(t, remaining, uploadReadTimeout)
			case <-time.After(2 * time.Second):
				t.Fatal("read deadline was not set before waiting in the gate queue")
			}
			select {
			case <-done:
				t.Fatal("request should still be queued while the gate token is held")
			default:
			}
			gate.Release()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("queued request did not resume after gate release")
			}
		})
	}
}

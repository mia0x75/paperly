package api

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"

	"paperly/internal/service"
	"paperly/internal/system"
)

// hugePNG builds a PNG whose long edge exceeds maxImageLongEdge (16384).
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
// maxImageLongEdge is rejected with 400 before transcode.
func TestAPIRefusesOversizedImage(t *testing.T) {
	e := newPaperTestServer(t)
	status, resp := uploadMultipart(t, e, "/api/exams/upload", "huge.png", hugePNG(maxImageLongEdge+1), nil)
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, float64(CodeValidation), resp["code"])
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

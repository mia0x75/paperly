package api

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"

	"paperly/internal/config"
	"paperly/internal/service"
)

// newImageSettingsServer builds a test server mounting only the image-settings routes.
func newImageSettingsServer(t *testing.T) *echo.Echo {
	t.Helper()
	svc := service.NewImageSettings(config.Image{CompressPreset: 3}, filepath.Join(t.TempDir(), "config.json"))
	e := echo.New()
	NewImageSettingsHandler(svc).RegisterRoutes(e.Group("/api"))
	return e
}

func TestImageSettingsRoutesRegistered(t *testing.T) {
	e := newImageSettingsServer(t)
	routes := map[string]bool{}
	for _, r := range e.Router().Routes() {
		routes[r.Method+" "+r.Path] = true
	}
	for _, want := range []string{"GET /api/settings/image", "PUT /api/settings/image"} {
		require.True(t, routes[want], "缺少路由 %s", want)
	}
}

func TestImageSettingsGet(t *testing.T) {
	e := newImageSettingsServer(t)
	rec := doSettingsJSON(t, e, http.MethodGet, "/api/settings/image", "")
	require.Equal(t, http.StatusOK, rec.Code)
	data := decodeData(t, rec)
	require.EqualValues(t, 3, data["compress_preset"])
	require.NotContains(t, data, "read_only_env")
}

func TestImageSettingsEnvOverride(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	const original = `{"image":{"compress_preset":2}}`
	require.NoError(t, os.WriteFile(path, []byte(original), 0600))
	t.Setenv(config.EnvConfigPath, path)
	t.Setenv(config.EnvImageCompressPreset, " 4 ")
	cfg, err := config.Load()
	require.NoError(t, err)
	e := echo.New()
	NewImageSettingsHandler(service.NewImageSettings(cfg.Image, path)).RegisterRoutes(e.Group("/api"))

	rec := doSettingsJSON(t, e, http.MethodPut, "/api/settings/image", `{"compress_preset":5}`)
	require.Equal(t, http.StatusConflict, rec.Code)
	require.Contains(t, decodeErr(t, rec).Message, config.EnvImageCompressPreset)
	data := decodeData(t, doSettingsJSON(t, e, http.MethodGet, "/api/settings/image", ""))
	require.EqualValues(t, 4, data["compress_preset"])
	require.Equal(t, config.EnvImageCompressPreset, data["read_only_env"])
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, string(raw))
}

func TestImageSettingsUpdateRoundTrip(t *testing.T) {
	e := newImageSettingsServer(t)
	rec := doSettingsJSON(t, e, http.MethodPut, "/api/settings/image", `{"compress_preset":5}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.EqualValues(t, 5, decodeData(t, rec)["compress_preset"])

	// Read-back is consistent.
	rec = doSettingsJSON(t, e, http.MethodGet, "/api/settings/image", "")
	require.EqualValues(t, 5, decodeData(t, rec)["compress_preset"])
}

func TestImageSettingsUpdateRejectsOutOfRange(t *testing.T) {
	e := newImageSettingsServer(t)
	rec := doSettingsJSON(t, e, http.MethodPut, "/api/settings/image", `{"compress_preset":9}`)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, CodeInvalidInput, decodeErr(t, rec).Code)
}

func TestImageSettingsUpdateRejectsBadBody(t *testing.T) {
	e := newImageSettingsServer(t)
	rec := doSettingsJSON(t, e, http.MethodPut, "/api/settings/image", `{"compress_preset":"x"}`)
	require.Equal(t, http.StatusBadRequest, rec.Code)
}

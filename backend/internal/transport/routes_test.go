package transport

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	keyApp "quicc/online/internal/app/key"
	"quicc/online/internal/infra/database/models"
	"quicc/online/internal/infra/database/repositories"
	"quicc/online/internal/migrations"
	"quicc/online/internal/observability"
	handler "quicc/online/internal/transport/handlers"
	custom_middlewares "quicc/online/internal/transport/middleware"

	"github.com/alexedwards/argon2id"
	"github.com/labstack/echo/v5"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	_ "modernc.org/sqlite"
)

const testPasscode = "iss092-admin-passcode"

// newRoutedServer wires the real route table with the real admin and vendor
// middlewares over an in-memory key store holding one active key ("live").
func newRoutedServer(t *testing.T) (*echo.Echo, *sql.DB) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	require.NoError(t, migrations.Apply(context.Background(), db))

	meters, err := observability.NewMeters()
	require.NoError(t, err)
	svc := keyApp.NewKeyService(repositories.NewKeyRepository(models.New(db), zerolog.Nop()), zerolog.Nop(), meters)
	require.NoError(t, svc.Bootstrap(context.Background(), "live"))

	hash, err := argon2id.CreateHash(testPasscode, &argon2id.Params{Memory: 8 * 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	require.NoError(t, err)
	cms := &CMS{
		AuthMiddleware:  custom_middlewares.RequireAuth(svc, meters),
		AdminMiddleware: custom_middlewares.AdminPasscodeMiddleware(hash, meters),
	}
	e := echo.New()
	RegisterRoutes(e, cms, handler.NewHandler(svc, nil, meters, zerolog.Nop()))
	return e, db
}

func call(e *echo.Echo, method, path string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(""))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func countKeys(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM api_keys`).Scan(&n))
	return n
}

// ISS-092 (PT-02, ATK-HOOK-06): an anonymous GET /api/v1/generate staged a
// Primed key (displacing any pending one), which the admin /set then promoted
// to Active. /generate is admin-only now, and a refused call changes nothing.
func TestGenerate_RefusesWithoutAdminPasscode(t *testing.T) {
	e, db := newRoutedServer(t)
	before := countKeys(t, db)

	for name, hdr := range map[string]map[string]string{
		"no header":      nil,
		"wrong passcode": {"X-Admin-Passcode": "guess"},
		"vendor bearer":  {"Authorization": "Bearer live"},
	} {
		rec := call(e, "GET", "/api/v1/generate", hdr)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, "%s: %s", name, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), `"key"`, name)
	}
	assert.Equal(t, before, countKeys(t, db), "a refused /generate must not store a key")

	var primed int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM api_keys WHERE status='primed'`).Scan(&primed))
	assert.Zero(t, primed)
}

// A pending (primed) key staged by the operator survives an anonymous
// /generate, so the next /set still promotes the operator's key.
func TestGenerate_AnonymousCannotDisplacePendingKey(t *testing.T) {
	e, db := newRoutedServer(t)
	admin := map[string]string{"X-Admin-Passcode": testPasscode}

	rec := call(e, "GET", "/api/v1/generate", admin)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var ownerKeyID string
	require.NoError(t, db.QueryRow(`SELECT id FROM api_keys WHERE status='primed'`).Scan(&ownerKeyID))

	rec = call(e, "GET", "/api/v1/generate", nil)
	require.Equal(t, http.StatusUnauthorized, rec.Code)

	rec = call(e, "GET", "/api/v1/set", admin)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), ownerKeyID, "/set must promote the operator's key")
}

func TestGenerate_WithAdminPasscodeMintsPrimedKey(t *testing.T) {
	e, db := newRoutedServer(t)
	before := countKeys(t, db)

	rec := call(e, "GET", "/api/v1/generate", map[string]string{"X-Admin-Passcode": testPasscode})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"key"`)
	assert.Equal(t, before+1, countKeys(t, db))
}

// Every route that mints, promotes, reads or retires a key is admin-gated, in
// the served table (/__routes) and on the wire: an anonymous call is a 401.
func TestKeyRoutes_AllAdminGated(t *testing.T) {
	e, _ := newRoutedServer(t)
	keyRoutes := map[string]bool{
		"GET /api/v1/generate":         true,
		"GET /api/v1/set":              true,
		"POST /api/v1/setKey":          true,
		"GET /api/v1/getKey":           true,
		"GET /api/v1/keys":             true,
		"POST /api/v1/keys/:id/retire": true,
	}
	seen := 0
	mark := func(next echo.HandlerFunc) echo.HandlerFunc { return next }
	for _, r := range routeTable(&CMS{AuthMiddleware: mark, AdminMiddleware: mark}, &handler.Handler{}) {
		id := r.Method + " " + r.Path
		if !keyRoutes[id] {
			continue
		}
		seen++
		assert.Equal(t, "admin", r.Auth, "%s must be listed as admin", id)
		assert.NotEmpty(t, r.MW, "%s must carry the admin middleware", id)

		path := strings.Replace(r.Path, ":id", "some-id", 1)
		rec := call(e, r.Method, path, nil)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, "anonymous %s", id)
	}
	assert.Equal(t, len(keyRoutes), seen, "a key route went missing from the table")
}

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/hallelujah-shih/ssh-multihop/internal/db"
	"github.com/hallelujah-shih/ssh-multihop/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// updateTestRouter registers the routes exercised by the update tests so the
// real gin path parameter handling is used.
func updateTestRouter(handlers *Handlers) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/api/v1/forwards", handlers.ListForwards)
	router.GET("/api/v1/forwards/:id", handlers.GetForward)
	router.PATCH("/api/v1/forwards/:id", handlers.UpdateForward)
	return router
}

// TestUpdateForward exercises the PATCH happy path in both directions and
// verifies the GET responses expose the enabled flag.
func TestUpdateForward(t *testing.T) {
	database := db.NewTestDB(t)
	svc, err := service.NewWithContext(context.Background(), database)
	require.NoError(t, err)
	handlers := New(svc, database)
	router := updateTestRouter(handlers)

	forward := &db.Forward{
		Type:        db.LocalListenToRemote,
		ListenHost:  "local",
		ServiceHost: "remote",
		ListenAddr:  ":8080",
		ServiceAddr: ":9090",
	}
	require.NoError(t, svc.CreateForward(forward))

	// Disable
	body, _ := json.Marshal(map[string]any{"enabled": false})
	req, _ := http.NewRequest("PATCH", "/api/v1/forwards/"+forward.ID, bytes.NewBuffer(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)

	var updated db.Forward
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &updated))
	assert.Equal(t, forward.ID, updated.ID)
	assert.False(t, updated.Enabled, "response must reflect enabled=false")

	// GET /forwards/:id exposes enabled
	req, _ = http.NewRequest("GET", "/api/v1/forwards/"+forward.ID, nil)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	var detail map[string]interface{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	assert.Equal(t, false, detail["enabled"], "GET /forwards/:id must include enabled")

	// GET /forwards exposes enabled
	req, _ = http.NewRequest("GET", "/api/v1/forwards", nil)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	var list []map[string]interface{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Len(t, list, 1)
	assert.Equal(t, false, list[0]["enabled"], "GET /forwards must include enabled")

	// Re-enable
	body, _ = json.Marshal(map[string]any{"enabled": true})
	req, _ = http.NewRequest("PATCH", "/api/v1/forwards/"+forward.ID, bytes.NewBuffer(body))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &updated))
	assert.True(t, updated.Enabled, "response must reflect enabled=true")
}

// TestUpdateForwardInvalidBody tests 400 on missing or invalid bodies.
func TestUpdateForwardInvalidBody(t *testing.T) {
	database := db.NewTestDB(t)
	svc, err := service.NewWithContext(context.Background(), database)
	require.NoError(t, err)
	handlers := New(svc, database)
	router := updateTestRouter(handlers)

	forward := &db.Forward{
		Type:        db.LocalListenToRemote,
		ListenHost:  "local",
		ServiceHost: "remote",
		ListenAddr:  ":8081",
		ServiceAddr: ":9091",
	}
	require.NoError(t, svc.CreateForward(forward))

	tests := []struct {
		name string
		body string
	}{
		{"empty body", ""},
		{"missing enabled field", "{}"},
		{"enabled not a boolean", `{"enabled": "maybe"}`},
		{"malformed json", `{"enabled":`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, _ := http.NewRequest("PATCH", "/api/v1/forwards/"+forward.ID, bytes.NewBufferString(tt.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusBadRequest, rec.Code, "expected 400 for %s", tt.name)

			// The forward must be untouched by a rejected request.
			saved, err := database.GetForward(forward.ID)
			require.NoError(t, err)
			assert.True(t, saved.Enabled, "rejected request must not change enabled")
		})
	}
}

// TestUpdateForwardUnknownId tests 404 on an unknown forward id.
func TestUpdateForwardUnknownId(t *testing.T) {
	database := db.NewTestDB(t)
	svc, err := service.NewWithContext(context.Background(), database)
	require.NoError(t, err)
	handlers := New(svc, database)
	router := updateTestRouter(handlers)

	body, _ := json.Marshal(map[string]any{"enabled": false})
	req, _ := http.NewRequest("PATCH", "/api/v1/forwards/does-not-exist", bytes.NewBuffer(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)

	var response map[string]interface{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	assert.Equal(t, "Forward not found", response["error"])
	assert.Equal(t, "NOT_FOUND", response["code"])
}

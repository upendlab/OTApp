package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestJSONResponseEnvelope(t *testing.T) {
	success := httptest.NewRecorder()
	writeJSON(success, http.StatusOK, map[string]any{"latest": map[string]any{"version": "1.2.3"}})
	var body struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Latest struct {
				Version string `json:"version"`
			} `json:"latest"`
		} `json:"data"`
		Latest struct {
			Version string `json:"version"`
		} `json:"latest"`
	}
	if err := json.Unmarshal(success.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Code != "OK" || body.Message != "success" || body.Data.Latest.Version != "1.2.3" || body.Latest.Version != "" {
		t.Fatalf("unexpected success response: %s", success.Body)
	}

	failure := httptest.NewRecorder()
	writeJSONError(failure, http.StatusNotFound, "missing")
	var result struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Data    any    `json:"data"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(failure.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if failure.Code != http.StatusNotFound || result.Code != "NOT_FOUND" || result.Message != "missing" || result.Data != nil || result.Error != "" {
		t.Fatalf("unexpected error response: %s", failure.Body)
	}
}

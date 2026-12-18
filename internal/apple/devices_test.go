package apple

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"otapp/internal/config"
)

type deviceTransport func(*http.Request) (*http.Response, error)

func (f deviceTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDevicePages(t *testing.T) {
	c := NewClient(&config.Config{Apple: config.AppleConfig{KeyID: "k", IssuerID: "i", P8Path: "p"}})
	c.token = "test"
	c.tokenExp = time.Now().Add(time.Hour)
	c.httpClient.Transport = deviceTransport(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		body := `{"data":[{"id":"1","attributes":{"udid":"a","status":"ENABLED"}}]}`
		switch {
		case q.Get("cursor") == "2":
			body = `{"data":[{"id":"2","attributes":{"udid":"b","status":"DISABLED","deviceClass":"IPAD"}}]}`
		case q.Get("filter[platform]") != "IOS":
			t.Fatal("missing platform")
		case q.Get("filter[status]") == "":
			body = strings.TrimSuffix(body, "}") + `,"links":{"next":"` + ascBaseURL + `/devices?cursor=2"}}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	all, err := c.ListIOSDevices(false)
	if err != nil || len(all) != 2 || all[1].Attributes.Class != "IPAD" {
		t.Fatal(all, err)
	}
	ids, udids, err := c.ListEnabledIOSDevices()
	if err != nil || len(ids) != 1 || udids[0] != "a" {
		t.Fatal(ids, udids, err)
	}
}

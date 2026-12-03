package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/chewe-ai/chewe/internal/gateway"
)

func TestHealthHandler(t *testing.T) {
	h := gateway.Health{Started: time.Now().Add(-time.Minute), Channels: []gateway.ChannelHealth{{Name: "slack", State: gateway.StateRunning}}}
	srv := httptest.NewServer(HealthHandler("v1.2.3", func() gateway.Health { return h }))
	defer srv.Close()

	get := func() (int, healthReport) {
		resp, err := http.Get(srv.URL + "/healthz")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var rep healthReport
		if err := json.NewDecoder(resp.Body).Decode(&rep); err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, rep
	}
	code, rep := get()
	if code != 200 || rep.Status != "ok" || rep.Version != "v1.2.3" || len(rep.Channels) != 1 || rep.Uptime == "" {
		t.Fatalf("%d %+v", code, rep)
	}
	h.Channels[0].State = gateway.StateReconnecting
	if code, rep := get(); code != http.StatusServiceUnavailable || rep.Status != "degraded" {
		t.Fatalf("%d %+v", code, rep)
	}
	if resp, _ := http.Post(srv.URL+"/healthz", "text/plain", nil); resp == nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatal("only GET is served")
	}
}

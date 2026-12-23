package controllerwhatsapp_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	controllerwhatsapp "github.com/sadensmol/autopilot/internal/controller/whatsapp"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

// Meta reaches the webhook only through Serve: it must answer at Path and stop cleanly with the service.
func TestServe_AnswersAtThePathAndStopsWhenTheServiceStops(t *testing.T) {
	addr := freeAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- controllerwhatsapp.Serve(ctx, addr, newWebhook().handler) }()

	url := "http://" + addr + controllerwhatsapp.Path + "?hub.mode=subscribe&hub.verify_token=" + verifyToken + "&hub.challenge=42"
	var body string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			body = string(raw)
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if body != "42" {
		t.Errorf("challenge answer = %q, want 42", body)
	}
	other, err := http.Get("http://" + addr + "/other")
	if err != nil {
		t.Fatal(err)
	}
	_ = other.Body.Close()
	if other.StatusCode != http.StatusNotFound {
		t.Errorf("status of another path = %d, want %d", other.StatusCode, http.StatusNotFound)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Serve after the stop = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return after the stop")
	}
}

func TestServe_BusyAddress_IsAnErrorThatNamesIt(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	err = controllerwhatsapp.Serve(context.Background(), ln.Addr().String(), newWebhook().handler)

	if err == nil || !strings.Contains(err.Error(), ln.Addr().String()) {
		t.Errorf("err = %v, want a listen error that names %s", err, ln.Addr())
	}
}

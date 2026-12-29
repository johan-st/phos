package main

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseConfig(t *testing.T) {
	env := map[string]string{"PHOS_ADDR": "127.0.0.1:8000", "PHOS_STORE_DB": "archive.db", "PHOS_GCP_PROJECT": "my-project"}
	getenv := func(key string) string { return env[key] }
	addr, cfg, err := parseConfig([]string{"serve", "--addr", "127.0.0.1:9094", "--gcp-filter", "+service.name:checkout"}, getenv, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if addr != "127.0.0.1:9094" || cfg.StoreDB != "archive.db" || cfg.GCPProject != "my-project" || cfg.GCPFilter != "+service.name:checkout" {
		t.Fatalf("addr=%q cfg=%+v", addr, cfg)
	}
	for _, args := range [][]string{{"unknown"}, {"--unknown"}, {"--db="}, {"--addr="}} {
		if _, _, err := parseConfig(args, getenv, io.Discard); err == nil {
			t.Fatalf("accepted invalid arguments %v", args)
		}
	}
}

func TestHelpDoesNotStartService(t *testing.T) {
	var output strings.Builder
	if err := run(context.Background(), []string{"--help"}, func(string) string { return "" }, io.Discard, &output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "-trace-db") || !strings.Contains(output.String(), "127.0.0.1:9094") {
		t.Fatalf("missing help: %s", output.String())
	}
}

func TestReceiveConfig(t *testing.T) {
	pgEnv := func(key string) string {
		return map[string]string{"PHOS_STORE": "postgres", "PHOS_POSTGRES_DSN": "postgres://localhost/phos", "PHOS_RECEIVE": "true"}[key]
	}
	_, pg, err := parseConfig([]string{"serve", "--db="}, pgEnv, io.Discard)
	if err != nil || !pg.Receive || pg.Storage.Driver != "postgres" || pg.StoreDB != "" {
		t.Fatalf("PostgreSQL receiver: %v", err)
	}
	_, _, err = parseConfig(nil, func(key string) string {
		if key == "PHOS_RECEIVE" {
			return "invalid"
		}
		return ""
	}, io.Discard)
	if err == nil {
		t.Fatal("invalid PHOS_RECEIVE accepted")
	}
	for _, tc := range []struct {
		env     string
		args    []string
		receive bool
	}{
		{"", nil, false},
		{"", []string{"serve", "--receive"}, true},
		{"true", nil, true},
		{"true", []string{"--receive=false"}, false},
	} {
		_, cfg, err := parseConfig(tc.args, func(key string) string {
			if key == "PHOS_RECEIVE" {
				return tc.env
			}
			return ""
		}, io.Discard)
		if err != nil || cfg.Receive != tc.receive {
			t.Fatalf("env=%q args=%v: receive=%v err=%v", tc.env, tc.args, cfg.Receive, err)
		}
	}
}

type startedOutput struct{ line chan string }

func (w startedOutput) Write(data []byte) (int, error) {
	w.line <- string(data)
	return len(data), nil
}

func TestRunServesAndShutsDown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	output := startedOutput{line: make(chan string, 1)}
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"serve", "--addr", "127.0.0.1:0", "--db", filepath.Join(t.TempDir(), "dashboard.db")},
			func(string) string { return "" }, output, io.Discard)
	}()
	var address string
	select {
	case line := <-output.line:
		address = strings.TrimSpace(strings.TrimPrefix(line, "Phos dashboard: "))
	case err := <-done:
		t.Fatalf("service exited during startup: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("service did not start")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: time.Second, Transport: transport}
	response, err := client.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		response.Body.Close()
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("dashboard status=%d", response.StatusCode)
	}
	stream, err := client.Get(strings.TrimSuffix(address, "/dashboard") + "/dashboard/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	if stream.StatusCode != http.StatusOK || stream.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("unexpected stream response: status=%d type=%q", stream.StatusCode, stream.Header.Get("Content-Type"))
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("service did not shut down with an active SSE client")
	}
}

func TestArchiveFlags(t *testing.T) {
	env := map[string]string{
		"PHOS_STORE": "postgres", "PHOS_ARCHIVE": "prod",
		"PHOS_POSTGRES_DSN": "postgres://user:secret@localhost/phos",
		"PHOS_NATS_URL":     "nats://user:secret@localhost",
		"PHOS_NATS_CREDS":   "/secret.creds",
	}
	getenv := func(k string) string { return env[k] }
	_, cfg, err := parseConfig([]string{"serve", "--nats"}, getenv, io.Discard)
	if err != nil || cfg.Storage.Driver != "postgres" || cfg.Storage.Archive != "prod" || cfg.Storage.DSN != env["PHOS_POSTGRES_DSN"] ||
		!cfg.NATS || cfg.NATSURL != env["PHOS_NATS_URL"] || cfg.NATSCreds != env["PHOS_NATS_CREDS"] {
		t.Fatal("missing archive configuration", err)
	}
	_, cfg, err = parseConfig([]string{"--store", "sqlite", "--db", "existing.db", "--archive", "local"}, getenv, io.Discard)
	if err != nil || cfg.Storage.Driver != "sqlite" || cfg.StoreDB != "existing.db" || cfg.NATS || cfg.Storage.Archive != "local" {
		t.Fatal("flag override failed", err)
	}
	env["PHOS_JAEGER_URL"] = "http://user:secret@localhost"
	var output strings.Builder
	if err := run(context.Background(), []string{"--help"}, getenv, io.Discard, &output); err != nil || strings.Contains(output.String(), "secret") {
		t.Fatal("unsafe help output", err)
	}
	delete(env, "PHOS_POSTGRES_DSN")
	for _, args := range [][]string{{"--store", "postgres"}, {"--store", "unknown"}, {"--store", "sqlite", "--archive="}} {
		if _, _, err := parseConfig(args, getenv, io.Discard); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}

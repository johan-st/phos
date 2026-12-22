// Package testserver isolates the real services used by integration tests.
package testserver

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// Destructive retention tests always use a private, disposable NATS server.
func NATS(t *testing.T) *nats.Conn {
	t.Helper()
	bin := os.Getenv("PHOS_TEST_NATS_SERVER")
	if bin == "" {
		t.Skip("set PHOS_TEST_NATS_SERVER to a nats-server binary for JetStream integration tests")
	}
	dir := t.TempDir()
	cmd := exec.Command(bin, "-a", "127.0.0.1", "-p", "-1", "-js", "-sd", dir, "--ports_file_dir", dir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	var nc *nats.Conn
	Eventually(t, func() bool {
		files, _ := filepath.Glob(filepath.Join(dir, "*.ports"))
		if len(files) == 0 {
			return false
		}
		body, _ := os.ReadFile(files[0])
		var ports struct {
			NATS []string `json:"nats"`
		}
		if json.Unmarshal(body, &ports) != nil || len(ports.NATS) == 0 {
			return false
		}
		var err error
		nc, err = nats.Connect(ports.NATS[0], nats.Timeout(time.Second))
		return err == nil
	})
	t.Cleanup(nc.Close)
	return nc
}

func Eventually(t *testing.T, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for JetStream")
}

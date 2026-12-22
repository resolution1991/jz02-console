package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

// JZ02_TEST_OPENSSH=1 go test -count=1 -run '^TestRelayOpenSSH$' -v
//
// The Python peer supplies temporary public keys and unused ports, then runs
// the exported configuration against the actual OpenSSH client and daemon.
func TestRelayOpenSSH(t *testing.T) {
	if os.Getenv("JZ02_TEST_OPENSSH") != "1" {
		t.Skip("set JZ02_TEST_OPENSSH=1 to run the native loopback sshd fixture")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", "-B", "deploy/test_relay_openssh.py")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		if cmd.ProcessState == nil {
			cmd.Wait()
		}
	})
	peer := bufio.NewReader(out)
	line, err := peer.ReadBytes('\n')
	if err != nil {
		cmd.Wait()
		t.Fatalf("failed to initialize SSH fixture: %v\n%s", err, stderr.String())
	}
	state := relayState{Configured: true}
	if err := json.Unmarshal(line, &state); err != nil {
		t.Fatal(err)
	}
	files := make(map[string]string)
	for _, kind := range []string{"ssh-config", "known_hosts"} {
		name, data, err := relayExport(kind, state)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = data
	}
	if err := json.NewEncoder(in).Encode(files); err != nil {
		t.Fatal(err)
	}
	in.Close()
	result, err := io.ReadAll(peer)
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("OpenSSH fixture failed: %v\n%s", err, stderr.String())
	}
	t.Logf("%s", result)
}

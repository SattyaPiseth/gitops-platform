package reload

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Run only the disposable copy of this test executable. It has no Vault client.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "server" && os.Getenv("V5_TEST_CHILD") == "yes" {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGHUP)
		fmt.Println("ready")
		select {
		case <-ch:
			fmt.Println("observed")
		case <-time.After(15 * time.Second):
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func TestLocalSignal(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Fatal("run the fixture without root")
	}
	pool, a, b := fixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	binary := filepath.Join(t.TempDir(), "vault")
	exe, err := os.Executable()
	check(t, err)
	data, err := os.ReadFile(exe)
	check(t, err)
	check(t, os.WriteFile(binary, data, 0700))
	cmd := exec.CommandContext(ctx, binary, "server")
	cmd.Env = []string{"V5_TEST_CHILD=yes"}
	out, err := cmd.StdoutPipe()
	check(t, err)
	check(t, cmd.Start())
	defer func() { cancel(); _ = cmd.Wait() }()
	lines := bufio.NewScanner(out)
	if !lines.Scan() || lines.Text() != "ready" {
		t.Fatal("missing mock")
	}
	pid := cmd.Process.Pid
	tick, err := start(pid)
	check(t, err)
	id := Identity{"pod", 0, Process{pid, tick, digest(data)}}
	stop := filepath.Join(t.TempDir(), "DISABLE")
	l := local{id, pool, projection(t, a), false, stop}
	m, err := l.Inspect(ctx)
	check(t, err)
	if l.Reload(ctx, m) == nil {
		t.Fatal("disabled")
	}
	l.enabled = true
	check(t, os.WriteFile(stop, nil, 0600))
	if l.Reload(ctx, m) == nil {
		t.Fatal("stop file ignored")
	}
	check(t, os.Remove(stop))
	mismatch := l
	mismatch.volume = projection(t, pair{a.public, b.key, nil})
	if _, err := mismatch.Inspect(ctx); err == nil {
		t.Fatal("key mismatch")
	}
	wrong := l
	wrong.identity.Process.Binary = digest(nil)
	w, err := wrong.Inspect(ctx)
	check(t, err)
	if wrong.Reload(ctx, w) == nil {
		t.Fatal("wrong executable")
	}
	wrong = l
	wrong.identity.Process.Start++
	w, err = wrong.Inspect(ctx)
	check(t, err)
	if wrong.Reload(ctx, w) == nil {
		t.Fatal("PID reuse")
	}
	if _, err := start(os.Getpid()); err == nil {
		t.Fatal("unrelated process allowed")
	}
	changed := l
	changed.volume = projection(t, b)
	if changed.Reload(ctx, m) == nil {
		t.Fatal("generation drift")
	}
	check(t, l.Reload(ctx, m))
	if !lines.Scan() || lines.Text() != "observed" {
		t.Fatal("missing SIGHUP")
	}
}

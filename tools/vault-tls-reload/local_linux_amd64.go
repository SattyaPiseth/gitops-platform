package reload

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func certificates(data []byte) ([]*x509.Certificate, error) {
	var out []*x509.Certificate
	for len(bytes.TrimSpace(data)) > 0 {
		data = bytes.TrimSpace(data)
		b, rest := pem.Decode(data)
		if b == nil || b.Type != "CERTIFICATE" || len(b.Headers) > 0 || !bytes.HasPrefix(data, []byte("-----BEGIN CERTIFICATE-----")) || bytes.Count(data[:len(data)-len(rest)], []byte("-----BEGIN ")) != 1 {
			return nil, invalid("PEM")
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return nil, invalid("X509")
		}
		out = append(out, c)
		data = rest
	}
	if len(out) == 0 {
		return nil, invalid("PEM")
	}
	return out, nil
}

type Process struct {
	PID    int
	Start  uint64
	Binary string
}

func (p Process) valid() bool {
	b, err := hex.DecodeString(p.Binary)
	return p.PID > 0 && p.Start > 0 && err == nil && len(b) == 32
}

// local is deliberately package-private. No production transport or CLI.
// A future adapter must bind this to the member's own process namespace.
type local struct {
	identity Identity
	root     *x509.CertPool
	volume   string
	enabled  bool
	stopFile string
}

func (l local) stopped() bool {
	if !l.enabled || !filepath.IsAbs(l.stopFile) {
		return true
	}
	_, err := os.Lstat(l.stopFile)
	return !os.IsNotExist(err)
}

func (l local) Inspect(ctx context.Context) (Mount, error) {
	var m Mount
	if ctx.Err() != nil || !l.identity.Process.valid() || !filepath.IsAbs(l.volume) {
		return m, invalid("local input")
	}
	// Open a single kubelet atomic-writer generation, never two independent symlinks.
	root, err := os.OpenRoot(l.volume)
	if err != nil {
		return m, invalid("volume")
	}
	defer root.Close()
	gen, err := root.Readlink("..data")
	if err != nil || !strings.HasPrefix(gen, "..") || gen == ".." || filepath.Base(gen) != gen {
		return m, invalid("projection")
	}
	dir, err := root.OpenRoot(gen)
	if err != nil {
		return m, invalid("generation")
	}
	defer dir.Close()
	read := func(name string) ([]byte, error) {
		file, err := dir.Open(name)
		if err != nil {
			return nil, invalid("file")
		}
		defer file.Close()
		st, err := file.Stat()
		if err != nil || !st.Mode().IsRegular() || st.Size() > 256<<10 {
			return nil, invalid("size")
		}
		return io.ReadAll(io.LimitReader(file, 256<<10))
	}
	public, err := read("tls.crt")
	if err != nil {
		return m, invalid("certificate")
	}
	hash, err := validateLeaf(public, l.root)
	if err != nil {
		return m, err
	}
	key, err := read("tls.key")
	if err != nil {
		return m, invalid("key")
	}
	defer clear(key)
	block, rest := pem.Decode(key)
	if block == nil || len(bytes.TrimSpace(rest)) != 0 || !bytes.HasPrefix(bytes.TrimSpace(key), []byte("-----BEGIN ")) || bytes.Count(key, []byte("-----BEGIN ")) != 1 {
		return m, invalid("key format")
	}
	defer clear(block.Bytes)
	if _, err = tls.X509KeyPair(public, key); err != nil {
		return m, invalid("key pair")
	}
	current, err := root.Readlink("..data")
	if err != nil || current != gen || ctx.Err() != nil {
		return m, invalid("projection changed")
	}
	return Mount{l.identity, gen, hash}, nil
}

func start(pid int) (uint64, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, invalid("process")
	}
	fields := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+1:]))
	if len(fields) < 20 || fields[1] != strconv.Itoa(os.Getpid()) {
		return 0, invalid("stat")
	}
	return strconv.ParseUint(fields[19], 10, 64)
}

func processOK(ctx context.Context, p Process) bool {
	if !p.valid() || p.PID == os.Getpid() || os.Geteuid() == 0 {
		return false
	}
	base := fmt.Sprintf("/proc/%d/", p.PID)
	stat, err := os.Stat(base)
	if err != nil || stat.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return false
	}
	path, err := os.Readlink(base + "exe")
	if err != nil || filepath.Base(path) != "vault" {
		return false
	}
	args, err := os.ReadFile(base + "cmdline")
	fields := bytes.Split(args, []byte{0})
	if err != nil || len(fields) < 3 || filepath.Base(string(fields[0])) != "vault" || string(fields[1]) != "server" {
		return false
	}
	f, err := os.Open(base + "exe")
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 128<<10)
	for ctx.Err() == nil {
		n, err := f.Read(buf)
		h.Write(buf[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			return false
		}
	}
	tick, err := start(p.PID)
	return err == nil && tick == p.Start && ctx.Err() == nil && hex.EncodeToString(h.Sum(nil)) == p.Binary
}

// Linux x86-64 pidfd syscalls bind the target even under PID reuse.
// There is deliberately no kill-by-number fallback.
func (l local) Reload(ctx context.Context, want Mount) error {
	if l.stopped() || ctx.Err() != nil || want.Identity != l.identity || !l.identity.Process.valid() {
		return invalid("disabled or identity")
	}
	const pidfdOpen = 434
	const pidfdSendSignal = 424
	p := want.Identity.Process
	fd, _, errno := syscall.Syscall(pidfdOpen, uintptr(p.PID), 0, 0)
	if errno != 0 {
		return errors.New("pidfd unavailable")
	}
	defer syscall.Close(int(fd))
	if !processOK(ctx, p) {
		return invalid("server process")
	}
	now, err := l.Inspect(ctx)
	if err != nil || now != want || l.stopped() || ctx.Err() != nil {
		return invalid("signal precondition")
	}
	_, _, errno = syscall.Syscall6(pidfdSendSignal, fd, uintptr(syscall.SIGHUP), 0, 0, 0, 0)
	if errno != 0 {
		return errors.New("signal delivery failed")
	}
	return nil
}

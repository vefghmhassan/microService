// Package sshx runs commands on provisioned servers as root over SSH.
package sshx

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// Keypair is the panel's own key, generated once and injected into every
// server through the provider API and cloud-init.
type Keypair struct {
	Signer    ssh.Signer
	PublicKey string // authorized_keys format
}

// LoadOrCreateKey reads dir/id_ed25519, creating it on first use.
func LoadOrCreateKey(dir string) (*Keypair, error) {
	path := filepath.Join(dir, "id_ed25519")
	pemBytes, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		block, err := ssh.MarshalPrivateKey(priv, "microserver")
		if err != nil {
			return nil, err
		}
		pemBytes = pem.EncodeToMemory(block)
		if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(pemBytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	pub := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) + " microserver"
	return &Keypair{Signer: signer, PublicKey: pub}, nil
}

// Client is one SSH connection.
type Client struct {
	c       *ssh.Client
	HostKey string // authorized_keys form of the key the server presented
}

// Dial connects as root. knownHostKey pins the server's key (trust on first
// use): empty accepts any key and reports it back in Client.HostKey.
func Dial(ctx context.Context, host string, port int, kp *Keypair, knownHostKey string) (*Client, error) {
	return dialUser(ctx, host, port, "root", kp.Signer, knownHostKey)
}

func dialUser(ctx context.Context, host string, port int, user string, signer ssh.Signer, knownHostKey string) (*Client, error) {
	return dialWithAuth(ctx, host, port, user, ssh.PublicKeys(signer), knownHostKey)
}

func dialWithAuth(ctx context.Context, host string, port int, user string, auth ssh.AuthMethod, knownHostKey string) (*Client, error) {
	var seen string
	cfg := &ssh.ClientConfig{
		User:    user,
		Auth:    []ssh.AuthMethod{auth},
		Timeout: 15 * time.Second,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			got := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
			seen = got
			if knownHostKey != "" && knownHostKey != got && !slices.Contains(strings.Split(knownHostKey, ","), ssh.FingerprintSHA256(key)) {
				return fmt.Errorf("host key changed for %s", host)
			}
			return nil
		},
	}
	c, err := dialConfig(ctx, host, port, cfg)
	if err != nil {
		return nil, err
	}
	return &Client{c: c, HostKey: seen}, nil
}

func dialConfig(ctx context.Context, host string, port int, cfg *ssh.ClientConfig) (*ssh.Client, error) {
	addr := net.JoinHostPort(host, fmt.Sprint(port))
	d := net.Dialer{Timeout: cfg.Timeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(cfg.Timeout)
	if limit, ok := ctx.Deadline(); ok && limit.Before(deadline) {
		deadline = limit
	}
	_ = conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	sc, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	c := ssh.NewClient(sc, chans, reqs)
	go keepAlive(c, keepAliveEvery)
	return c, nil
}

// ProbeHost stops during key exchange, before any user authentication.
func ProbeHost(ctx context.Context, host string, port int) (string, error) {
	var fingerprint string
	stop := errors.New("SSH host key recorded")
	cfg := &ssh.ClientConfig{
		User: "microserver", Timeout: 15 * time.Second,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			fingerprint = ssh.FingerprintSHA256(key)
			return stop
		},
	}
	if _, err := dialConfig(ctx, host, port, cfg); !errors.Is(err, stop) {
		return "", err
	}
	return fingerprint, nil
}

// LoginAuth validates one supplied SSH credential without exposing parse errors
// that may contain material from the supplied key.
func LoginAuth(password, privateKey, passphrase string) (ssh.AuthMethod, error) {
	if password != "" && privateKey == "" && passphrase == "" {
		return ssh.Password(password), nil
	}
	if password != "" || privateKey == "" {
		return nil, errors.New("provide exactly one SSH password or private key")
	}
	var signer ssh.Signer
	var err error
	if passphrase == "" {
		signer, err = ssh.ParsePrivateKey([]byte(privateKey))
	} else {
		signer, err = ssh.ParsePrivateKeyWithPassphrase([]byte(privateKey), []byte(passphrase))
	}
	if err != nil {
		return nil, errors.New("invalid SSH private key or passphrase")
	}
	return ssh.PublicKeys(signer), nil
}

func DialLogin(ctx context.Context, host string, port int, user, knownHostKey string, auth ssh.AuthMethod) (*Client, error) {
	if knownHostKey == "" {
		return nil, errors.New("SSH host fingerprint is required")
	}
	return dialWithAuth(ctx, host, port, user, auth, knownHostKey)
}

// keepAliveEvery is how often a connection is probed (shortened by tests).
var keepAliveEvery = 15 * time.Second

// keepAlive probes the connection and closes it once the server stops
// answering. A server deleted at its provider sends no reset, so without this
// a command running on it would wait forever.
func keepAlive(c *ssh.Client, every time.Duration) {
	closed := make(chan struct{})
	go func() {
		_ = c.Wait()
		close(closed)
	}()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-closed:
			return
		case <-t.C:
		}
		res := make(chan error, 1)
		go func() {
			_, _, err := c.SendRequest("keepalive@openssh.com", true, nil)
			res <- err
		}()
		select {
		case err := <-res:
			if err != nil {
				c.Close()
				return
			}
		case <-time.After(2 * every):
			c.Close()
			return
		case <-closed:
			return
		}
	}
}

// DialRetry keeps trying until the server's sshd accepts our key; fresh
// servers take a while before cloud-init has installed it.
func DialRetry(ctx context.Context, host string, port int, kp *Keypair, knownHostKey string, timeout time.Duration) (*Client, error) {
	return dialRetryUser(ctx, host, port, "root", kp.Signer, knownHostKey, timeout, false)
}

// DialManaged waits for cloud-init to authorize the application key on a verified AWS host.
func DialManaged(ctx context.Context, host, user string, kp *Keypair, knownHostKey string, timeout time.Duration) (*Client, error) {
	if knownHostKey == "" {
		return nil, errors.New("SSH host fingerprint is required")
	}
	return dialRetryUser(ctx, host, 22, user, kp.Signer, knownHostKey, timeout, true)
}

func DialImported(ctx context.Context, host, user, privateKey, knownHostKey string, timeout time.Duration) (*Client, error) {
	if knownHostKey == "" {
		return nil, errors.New("SSH host fingerprint is required")
	}
	signer, err := ssh.ParsePrivateKey([]byte(privateKey))
	if err != nil {
		return nil, errors.New("invalid SSH private key or encrypted key")
	}
	return dialRetryUser(ctx, host, 22, user, signer, knownHostKey, timeout, false)
}

func dialRetryUser(ctx context.Context, host string, port int, user string, signer ssh.Signer, knownHostKey string, timeout time.Duration, retryAuth bool) (*Client, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var last error
	for {
		c, err := dialUser(ctx, host, port, user, signer, knownHostKey)
		if err == nil {
			return c, nil
		}
		last = err
		if strings.Contains(err.Error(), "host key changed") || (!retryAuth && strings.Contains(err.Error(), "unable to authenticate")) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("ssh %s: %w", host, last)
		case <-time.After(5 * time.Second):
		}
	}
}

func (c *Client) Close() error { return c.c.Close() }

// DialContext opens a TCP connection from the server's side, so services bound
// to the server's localhost (the 3x-ui panel) are reachable through the tunnel.
func (c *Client) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return c.c.DialContext(ctx, network, addr)
}

// Run executes cmd, streaming each output line to logLine, and returns the
// combined output. A non-zero exit is an error.
func (c *Client) Run(ctx context.Context, cmd string, logLine func(string)) (string, error) {
	sess, err := c.c.NewSession()
	if err != nil {
		return "", err
	}
	defer sess.Close()

	pr, pw := io.Pipe()
	sess.Stdout = pw
	sess.Stderr = pw
	var out bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			out.WriteString(line + "\n")
			if logLine != nil {
				logLine(stripANSI(line))
			}
		}
	}()

	if err := sess.Start(cmd); err != nil {
		pw.Close()
		<-done
		return "", err
	}
	waitErr := make(chan error, 1)
	go func() { waitErr <- sess.Wait() }()
	select {
	case err = <-waitErr:
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGKILL)
		// Do not depend on the server acknowledging anything.
		_ = sess.Close()
		err = ctx.Err()
	}
	pw.Close()
	<-done
	return out.String(), err
}

// ReadFile returns a remote file's contents.
func (c *Client) ReadFile(ctx context.Context, path string) (string, error) {
	return c.Run(ctx, "cat "+shellQuote(path), nil)
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// ShellQuote is exported for callers building commands.
func ShellQuote(s string) string { return shellQuote(s) }

func stripANSI(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && (s[j] < '@' || s[j] > '~') {
				j++
			}
			i = j
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// ParseEnv reads KEY=VALUE lines (as written to /etc/x-ui/install-result.env),
// accepting optional quotes.
func ParseEnv(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "export "))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		out[strings.TrimSpace(k)] = v
	}
	return out
}

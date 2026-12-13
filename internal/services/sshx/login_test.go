package sshx

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestAttachedSSHProbesWithoutCredentialsAndPinsBothLoginMethods(t *testing.T) {
	_, serverKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	host, err := ssh.NewSignerFromKey(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	_, loginKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	loginSigner, err := ssh.NewSignerFromKey(loginKey)
	if err != nil {
		t.Fatal(err)
	}
	var passwordChecks atomic.Int32
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(conn ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
			passwordChecks.Add(1)
			if conn.User() == "admin" && string(password) == " test password " {
				return nil, nil
			}
			return nil, errors.New("wrong login")
		},
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if conn.User() == "admin" && bytes.Equal(key.Marshal(), loginSigner.PublicKey().Marshal()) {
				return nil, nil
			}
			return nil, errors.New("wrong key")
		},
	}
	cfg.AddHostKey(host)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
				server, channels, requests, err := ssh.NewServerConn(conn, cfg)
				if err != nil {
					return
				}
				defer server.Close()
				go ssh.DiscardRequests(requests)
				for ch := range channels {
					_ = ch.Reject(ssh.Prohibited, "test requires authentication only")
				}
			}()
		}
	}()
	port := listener.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	fingerprint, err := ProbeHost(ctx, "127.0.0.1", port)
	if err != nil || fingerprint != ssh.FingerprintSHA256(host.PublicKey()) || passwordChecks.Load() != 0 {
		t.Fatalf("probe fingerprint=%q password requests=%d error=%v", fingerprint, passwordChecks.Load(), err)
	}

	auth, err := LoginAuth(" test password ", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DialLogin(ctx, "127.0.0.1", port, "admin", "SHA256:wrong", auth); err == nil || passwordChecks.Load() != 0 {
		t.Fatalf("wrong host pin ran password auth: %d attempts, %v", passwordChecks.Load(), err)
	}
	if c, err := DialLogin(ctx, "127.0.0.1", port, "admin", fingerprint, auth); err != nil {
		t.Fatal(err)
	} else {
		c.Close()
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(loginKey, "test", []byte("passphrase"))
	if err != nil {
		t.Fatal(err)
	}
	key := string(pem.EncodeToMemory(block))
	if _, err := LoginAuth("", key, "wrong"); err == nil {
		t.Fatal("wrong passphrase was accepted")
	}
	auth, err = LoginAuth("", key, "passphrase")
	if err != nil {
		t.Fatal(err)
	}
	if c, err := DialLogin(ctx, "127.0.0.1", port, "admin", fingerprint, auth); err != nil {
		t.Fatal(err)
	} else {
		c.Close()
	}
}

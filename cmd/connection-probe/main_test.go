package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"microserver/internal/services/connectionquality"
	"microserver/internal/services/linkgen"
)

// This optional test drives actual Xray processes to a local origin and a
// TLS WebSocket front. It uses no ISP device or hosted service.
func TestXrayProbeEndToEnd(t *testing.T) {
	binary := os.Getenv("CONNECTION_TEST_XRAY")
	if binary == "" {
		t.Skip("set CONNECTION_TEST_XRAY to run with Xray 26")
	}
	const identity = "11111111-2222-4333-8444-555555555555"
	const auth = "hysteria-test-login"
	verify := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, filepath.Base(r.URL.Path))
	}))
	defer verify.Close()
	client := newClient(nil)
	roots := x509.NewCertPool()
	roots.AddCert(verify.Certificate())
	client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots}
	r := runner{base: verify.URL, xray: binary, direct: client}

	verifyPort := verify.Listener.Addr().(*net.TCPAddr).Port
	vless := map[string]any{"decryption": "none", "clients": []any{map[string]string{"id": identity}}}
	direct := xrayOrigin(t, binary, verifyPort, "127.0.0.1", "tcp", "vless", vless, nil)
	ipv6 := xrayOrigin(t, binary, verifyPort, "::1", "tcp6", "vless", vless, nil)
	origin := xrayOrigin(t, binary, verifyPort, "127.0.0.1", "tcp", "vless", vless,
		map[string]any{"network": "ws", "wsSettings": map[string]string{"path": "/edge"}})
	upstream, err := url.Parse("http://" + origin)
	if err != nil {
		t.Fatal(err)
	}
	edge := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(upstream))
	defer edge.Close()
	_, edgePort, err := net.SplitHostPort(edge.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := sha256.Sum256(edge.Certificate().Raw)
	pin := hex.EncodeToString(fingerprint[:])

	cert := verify.TLS.Certificates[0]
	keyBytes, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes})
	hy := xrayOrigin(t, binary, verifyPort, "127.0.0.1", "udp", "hysteria",
		map[string]any{"version": 2, "clients": []any{map[string]string{"auth": auth, "email": "test"}}},
		map[string]any{"network": "hysteria", "security": "tls",
			"tlsSettings": map[string]any{"alpn": []string{"h3"}, "certificates": []any{
				map[string]any{"certificate": strings.Split(strings.TrimSpace(string(certPEM)), "\n"), "key": strings.Split(strings.TrimSpace(string(keyPEM)), "\n")},
			}}, "hysteriaSettings": map[string]int{"version": 2}})
	hyHash := sha256.Sum256(cert.Certificate[0])
	cases := []struct {
		name, link, pin, outcome string
		fragment                 bool
	}{
		{name: "TCP", link: "vless://" + identity + "@" + direct},
		{name: "IPv6", link: "vless://" + identity + "@" + ipv6},
		{name: "CDN", link: "vless://" + identity + "@localhost:" + edgePort + "?type=ws&path=%2Fedge&security=tls&sni=localhost", pin: pin},
		{name: "Clean IP", link: "vless://" + identity + "@127.0.0.1:" + edgePort + "?type=ws&path=%2Fedge&security=tls&sni=localhost", pin: pin},
		{name: "Fragment", link: "vless://" + identity + "@127.0.0.1:" + edgePort + "?type=ws&path=%2Fedge&security=tls&sni=localhost", pin: pin, fragment: true},
		{name: "Hysteria2", link: "hysteria2://" + auth + "@" + hy + "/?sni=localhost&alpn=h3", pin: hex.EncodeToString(hyHash[:])},
		{name: "invalid credential", link: "vless://11111111-2222-4333-8444-ffffffffffff@" + direct, outcome: connectionquality.Failed},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, frag, _, err := linkgen.OutboundFromLink(tc.link, "proxy", linkgen.JSONOptions{Fragment: tc.fragment})
			if err != nil {
				t.Fatal(err)
			}
			if tc.pin != "" {
				out["streamSettings"].(map[string]any)["tlsSettings"].(map[string]any)["pinnedPeerCertSha256"] = tc.pin
			}
			outbounds := []map[string]any{out}
			if frag {
				outbounds = append(outbounds, linkgen.FragmentOutbound())
			}
			raw, err := json.Marshal(outbounds)
			if err != nil {
				t.Fatal(err)
			}
			work := &connectionquality.Work{ID: uint(i + 1), Nonce: strings.Repeat("a", 64), Outbounds: raw}
			ctx, cancel := context.WithTimeout(context.Background(), 32*time.Second)
			defer cancel()
			result := r.measure(ctx, work)
			if tc.outcome == "" {
				tc.outcome = connectionquality.Passed
			}
			if result.Outcome != tc.outcome {
				t.Fatalf("expected %s, got %+v", tc.outcome, result)
			}
		})
	}
}

func xrayOrigin(t *testing.T, binary string, verifyPort int, ip, network, protocol string, settings, stream map[string]any) string {
	t.Helper()
	var port int
	if network == "udp" {
		s, err := net.ListenPacket("udp", net.JoinHostPort(ip, "0"))
		if err != nil {
			t.Fatal(err)
		}
		port = s.LocalAddr().(*net.UDPAddr).Port
		_ = s.Close()
	} else {
		s, err := net.Listen(network, net.JoinHostPort(ip, "0"))
		if err != nil {
			t.Fatal(err)
		}
		port = s.Addr().(*net.TCPAddr).Port
		_ = s.Close()
	}
	inbound := map[string]any{"listen": ip, "port": port, "protocol": protocol, "settings": settings}
	if stream != nil {
		inbound["streamSettings"] = stream
	}
	cfg, err := json.Marshal(map[string]any{
		"inbounds": []any{inbound},
		"outbounds": []any{map[string]any{"protocol": "freedom", "tag": "direct", "settings": map[string]any{
			"finalRules": []any{map[string]any{"action": "allow", "network": "tcp", "ip": []string{"127.0.0.1/32"}, "port": verifyPort}},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(t.TempDir(), "origin.json")
	if err := os.WriteFile(configPath, cfg, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, binary, "run", "-c", configPath)
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-done:
		output, err := exec.Command(binary, "run", "-test", "-c", configPath).CombinedOutput()
		t.Fatalf("Xray origin exited: %v %s", err, output)
	case <-time.After(250 * time.Millisecond):
	}
	return net.JoinHostPort(ip, strconv.Itoa(port))
}

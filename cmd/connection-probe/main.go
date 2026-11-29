// connection-probe runs on a Linux device whose Internet connection belongs
// to the operator being measured.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"microserver/internal/services/connectionquality"
)

const (
	maxWorkSize = 256 << 10
	pollEvery   = 30 * time.Second
)

type runner struct {
	base, token, xray string
	direct            *http.Client
}

func main() {
	xray := flag.String("xray", "xray", "path to the Xray executable")
	panel := flag.String("panel", os.Getenv("CONNECTION_PROBE_PANEL"), "the panel's HTTPS base URL")
	flag.Parse()
	token := strings.TrimSpace(os.Getenv("CONNECTION_PROBE_TOKEN"))
	if file := os.Getenv("CONNECTION_PROBE_TOKEN_FILE"); file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			log.Fatal("could not read the probe token file")
		}
		token = strings.TrimSpace(string(data))
	}
	base, err := url.Parse(strings.TrimSpace(*panel))
	if err != nil || base.Scheme != "https" || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		log.Fatal("a valid HTTPS panel URL is required")
	}
	if !connectionquality.ValidNonce(token) {
		log.Fatal("a valid CONNECTION_PROBE_TOKEN or CONNECTION_PROBE_TOKEN_FILE is required")
	}
	binary, err := exec.LookPath(*xray)
	if err != nil {
		log.Fatal("Xray executable not found")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	r := runner{base: strings.TrimRight(base.String(), "/") + connectionquality.ProbePath, token: token, xray: binary, direct: newClient(nil)}
	for ctx.Err() == nil {
		work, err := r.poll(ctx)
		if err != nil {
			log.Printf("poll: %v", err)
		}
		if work != nil {
			result := r.measure(ctx, work)
			for range 2 {
				err = r.submit(ctx, result)
				if err == nil || !sleepContext(ctx, 2*time.Second) {
					break
				}
			}
			if err != nil {
				log.Printf("submit result: %v", err)
			}
			// Continue after one second while useful work is available, and
			// leave time for other devices on the same operator to claim work.
			if !sleepContext(ctx, time.Second) {
				return
			}
			continue
		}
		if !sleepContext(ctx, pollEvery) {
			return
		}
	}
}

func sleepContext(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func newClient(proxy *url.URL) *http.Client {
	transport := &http.Transport{DisableKeepAlives: true, ForceAttemptHTTP2: true}
	if proxy != nil {
		transport.Proxy = http.ProxyURL(proxy)
	}
	return &http.Client{
		Transport: transport,
		Timeout:   12 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (r runner) call(ctx context.Context, path string, body any) (*http.Response, error) {
	var encoded []byte
	if body != nil {
		encoded, _ = json.Marshal(body)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.base+path, bytes.NewReader(encoded))
	if err != nil {
		return nil, errors.New("invalid API request")
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := r.direct.Do(req)
	if err != nil {
		return nil, errors.New("panel could not be reached")
	}
	return res, nil
}

func (r runner) poll(ctx context.Context) (*connectionquality.Work, error) {
	res, err := r.call(ctx, "/work", nil)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusNoContent:
		return nil, nil
	case http.StatusOK:
		var work connectionquality.Work
		if err := json.NewDecoder(io.LimitReader(res.Body, maxWorkSize)).Decode(&work); err != nil ||
			work.ID == 0 || !connectionquality.ValidNonce(work.Nonce) || len(work.Outbounds) == 0 {
			return nil, errors.New("invalid work from panel")
		}
		return &work, nil
	default:
		return nil, fmt.Errorf("panel replied HTTP %d", res.StatusCode)
	}
}

func (r runner) submit(ctx context.Context, result connectionquality.Result) error {
	res, err := r.call(ctx, "/results", result)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		return fmt.Errorf("panel replied HTTP %d", res.StatusCode)
	}
	return nil
}

func (r runner) measure(ctx context.Context, work *connectionquality.Work) connectionquality.Result {
	result := connectionquality.Result{ID: work.ID, Outcome: connectionquality.Unknown, Reason: "verifier"}
	target := r.base + "/verify/" + work.Nonce
	if match, _ := verify(ctx, r.direct, target, work.Nonce, 6*time.Second); !match {
		return result
	}

	result.Reason = "runner"
	coreCtx, stop := context.WithTimeout(ctx, 28*time.Second)
	defer stop()
	addr, done, cleanup, err := startXray(coreCtx, r.xray, work.Outbounds)
	if err != nil {
		return result
	}
	defer cleanup()

	started := time.Now()
	proxy := *r.direct
	transport := r.direct.Transport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(&url.URL{Scheme: "socks5h", Host: addr})
	proxy.Transport = transport
	match, transportErr := verify(coreCtx, &proxy, target, work.Nonce, 12*time.Second)
	result.LatencyMS = time.Since(started).Milliseconds()
	if match {
		result.Outcome, result.Reason = connectionquality.Passed, ""
		return result
	}
	select {
	case <-done:
		return result
	default:
	}
	if transportErr {
		if match, _ := verify(ctx, r.direct, target, work.Nonce, 6*time.Second); match {
			result.Outcome, result.Reason = connectionquality.Failed, "tunnel"
			return result
		}
	}
	result.Reason = "verifier"
	return result
}

func verify(ctx context.Context, client *http.Client, target, nonce string, timeout time.Duration) (match, transportError bool) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return false, false
	}
	res, err := client.Do(req)
	if err != nil {
		return false, true
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, int64(len(nonce)+1)))
	return err == nil && res.StatusCode == http.StatusOK && string(body) == nonce, false
}

func startXray(ctx context.Context, binary string, outbounds json.RawMessage) (string, <-chan struct{}, func(), error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, nil, err
	}
	addr := listener.Addr().String()
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()

	config, err := xrayConfig(port, outbounds)
	if err != nil {
		return "", nil, nil, err
	}
	dir, err := os.MkdirTemp("", "connection-probe-")
	if err != nil {
		return "", nil, nil, err
	}
	configPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(configPath, config, 0600); err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, nil, err
	}
	rctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(rctx, binary, "run", "-c", configPath)
	if err := cmd.Start(); err != nil {
		cancel()
		_ = os.RemoveAll(dir)
		return "", nil, nil, err
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	cleanup := func() {
		cancel()
		<-done
		_ = os.RemoveAll(dir)
	}
	readyCtx, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-readyCtx.Done():
			cleanup()
			return "", nil, nil, errors.New("Xray did not start in time")
		case <-done:
			cleanup()
			return "", nil, nil, errors.New("Xray did not start")
		case <-tick.C:
			if conn, err := (&net.Dialer{}).DialContext(readyCtx, "tcp", addr); err == nil {
				_ = conn.Close()
				return addr, done, cleanup, nil
			}
		}
	}
}

func xrayConfig(port int, outbounds json.RawMessage) ([]byte, error) {
	var shape []struct {
		Tag, Protocol string
	}
	if len(outbounds) > maxWorkSize || json.Unmarshal(outbounds, &shape) != nil || len(shape) == 0 || len(shape) > 8 ||
		shape[0].Tag != "proxy" {
		return nil, errors.New("invalid Xray outbound configuration")
	}
	switch shape[0].Protocol {
	case "vless", "vmess", "trojan", "shadowsocks", "hysteria":
	default:
		return nil, errors.New("unsupported Xray outbound protocol")
	}
	for _, helper := range shape[1:] {
		if helper.Protocol != "freedom" || helper.Tag == "proxy" || helper.Tag == "" {
			return nil, errors.New("invalid Xray helper")
		}
	}
	return json.Marshal(map[string]any{
		"log": map[string]string{"loglevel": "none"},
		"inbounds": []any{map[string]any{
			"listen": "127.0.0.1", "port": port, "protocol": "socks", "tag": "probe",
			"settings": map[string]any{"udp": false},
		}},
		"outbounds": outbounds,
		"routing": map[string]any{"domainStrategy": "AsIs", "rules": []any{
			map[string]any{"type": "field", "inboundTag": []string{"probe"}, "outboundTag": "proxy"},
		}},
	})
}

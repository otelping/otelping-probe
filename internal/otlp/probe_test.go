package otlp_test

import (
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otelping/otelping-probe/internal/checker"
	"github.com/otelping/otelping-probe/internal/config"
	"github.com/otelping/otelping-probe/internal/otlp"
)

func TestEndToEndCheckersYAMLConfigAndOTLPExport(t *testing.T) {
	ctx := context.Background()

	// 1. Local internal HTTPS server with valid 45-day self-signed cert tested via tls_ca_file
	priv, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-1 * time.Hour),
		NotAfter:     time.Now().Add(45 * 24 * time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	derBytes, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	caPath := filepath.Join(t.TempDir(), "internal-ca.pem")
	pemCert := tlsCertPEM(derBytes)
	if err := os.WriteFile(caPath, pemCert, 0o600); err != nil {
		t.Fatalf("write CA pem: %v", err)
	}

	var gotTraceparents []string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTraceparents = append(gotTraceparents, r.Header.Get("traceparent"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"healthy","db":"connected"}`))
	}))
	srv.TLS = &tls.Config{
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{derBytes},
			PrivateKey:  priv,
		}},
	}
	srv.StartTLS()
	defer srv.Close()

	// 2. Local TCP listener (simulating internal Postgres/Redis port)
	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer tcpLn.Close()
	go func() {
		for {
			c, err := tcpLn.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	// 3. Mock OTLP/HTTP collector endpoint verifying gzip + Bearer header + OTLP JSON schema
	var gotAuth, gotEncoding string
	var gotBody []byte
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/metrics" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		gotEncoding = r.Header.Get("Content-Encoding")
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			http.Error(w, "bad gzip", http.StatusBadRequest)
			return
		}
		defer gz.Close()
		gotBody, _ = io.ReadAll(gz)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer collector.Close()

	// 4. Write YAML config with ${ENV} expansion and load it
	t.Setenv("TEST_OTELPING_KEY", "otp_live_test_secret_123")
	yamlFile := filepath.Join(t.TempDir(), "otelping.yaml")
	yamlContent := `endpoint: "` + collector.URL + `"
api_key: "${TEST_OTELPING_KEY}"
region: "k8s-eu-west-internal"
interval: "10s"

checks:
  - name: "Internal Billing API"
    group: "Core-Services"
    kind: "http"
    target: "` + srv.URL + `/healthz"
    keyword: "healthy"
    tls_ca_file: "` + caPath + `"
  - name: "Internal Traced API"
    group: "Core-Services"
    kind: "http"
    target: "` + srv.URL + `/healthz"
    keyword: "healthy"
    inject_traceparent: true
    tls_ca_file: "` + caPath + `"
  - name: "Internal Postgres Primary"
    group: "Core-Services"
    kind: "tcp"
    target: "tcp://` + tcpLn.Addr().String() + `"
`
	if err := os.WriteFile(yamlFile, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}

	cfg, err := config.Load(yamlFile)
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	if cfg.APIKey != "otp_live_test_secret_123" || len(cfg.Checks) != 3 {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}

	var results []checker.Result
	for _, c := range cfg.Checks {
		r := checker.Run(ctx, c)
		if !r.Passed {
			t.Fatalf("expected check %q to pass, got err=%q status=%d", c.Name, r.ErrorMessage, r.StatusCode)
		}
		if len(r.TraceID) != 32 || len(r.SpanID) != 16 {
			t.Fatalf("expected 32-hex TraceID and 16-hex SpanID on %q, got trace=%q span=%q", c.Name, r.TraceID, r.SpanID)
		}
		results = append(results, r)
	}
	if results[0].CertDaysLeft < 43 || results[0].CertDaysLeft > 45 {
		t.Fatalf("expected ~44 TLS cert days remaining, got %d", results[0].CertDaysLeft)
	}
	if len(gotTraceparents) != 2 || gotTraceparents[0] != "" {
		t.Fatalf("expected default inject_traceparent=false to omit traceparent on check #1, got %q", gotTraceparents)
	}
	wantTP := "00-" + results[1].TraceID + "-" + results[1].SpanID + "-01"
	if gotTraceparents[1] != wantTP {
		t.Fatalf("expected opt-in traceparent %q, got %q", wantTP, gotTraceparents[1])
	}

	exp := otlp.NewExporter(cfg.Endpoint, cfg.APIKey, cfg.Region, cfg.Headers)
	if err := exp.Export(ctx, results); err != nil {
		t.Fatalf("Export failed: %v", err)
	}
	if gotAuth != "Bearer otp_live_test_secret_123" || gotEncoding != "gzip" {
		t.Fatalf("unexpected OTLP headers: auth=%q encoding=%q", gotAuth, gotEncoding)
	}
	var parsed map[string]any
	if err := json.Unmarshal(gotBody, &parsed); err != nil {
		t.Fatalf("invalid OTLP JSON payload: %v", err)
	}
	bodyStr := string(gotBody)
	for _, want := range []string{"Internal Billing API", "Internal Postgres Primary", "Core-Services", "k8s-eu-west-internal", "tls.cert.days_remaining", "check.passed", "span.id", "net.tcp.duration"} {
		if !strings.Contains(bodyStr, want) {
			t.Fatalf("expected %q in exported OTLP JSON: %s", want, bodyStr)
		}
	}
}

func tlsCertPEM(der []byte) []byte {
	const lineLen = 64
	b64 := base64EncodeStd(der)
	var sb strings.Builder
	sb.WriteString("-----BEGIN CERTIFICATE-----\n")
	for i := 0; i < len(b64); i += lineLen {
		end := i + lineLen
		if end > len(b64) {
			end = len(b64)
		}
		sb.WriteString(b64[i:end] + "\n")
	}
	sb.WriteString("-----END CERTIFICATE-----\n")
	return []byte(sb.String())
}

func base64EncodeStd(src []byte) string {
	const encodeStd = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	var out strings.Builder
	for i := 0; i < len(src); i += 3 {
		rem := len(src) - i
		var b0, b1, b2 byte
		b0 = src[i]
		if rem > 1 {
			b1 = src[i+1]
		}
		if rem > 2 {
			b2 = src[i+2]
		}
		out.WriteByte(encodeStd[b0>>2])
		out.WriteByte(encodeStd[((b0&0x03)<<4)|(b1>>4)])
		if rem > 1 {
			out.WriteByte(encodeStd[((b1&0x0f)<<2)|(b2>>6)])
		} else {
			out.WriteByte('=')
		}
		if rem > 2 {
			out.WriteByte(encodeStd[b2&0x3f])
		} else {
			out.WriteByte('=')
		}
	}
	return out.String()
}

func TestCheckConfirmationRetries(t *testing.T) {
	ctx := context.Background()

	// 1. Flaky server fails first 2 attempts (503) and succeeds on attempt 3 (200)
	var flakyHits atomic.Int32
	flakySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := flakyHits.Add(1)
		if n <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer flakySrv.Close()

	// 2. Hard-down server always returns 502
	var downHits atomic.Int32
	downSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer downSrv.Close()

	yamlFile := filepath.Join(t.TempDir(), "retries.yaml")
	yamlContent := `endpoint: "https://app.otelping.eu"
api_key: "otp_live_test"
region: "test-lan"
retry_delay: "100ms"

checks:
  - name: "Flaky IoT"
    kind: "http"
    target: "` + flakySrv.URL + `"
  - name: "Hard Down"
    kind: "http"
    target: "` + downSrv.URL + `"
  - name: "No Retry Check"
    kind: "http"
    target: "` + downSrv.URL + `"
    retries: 0
`
	if err := os.WriteFile(yamlFile, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}
	cfg, err := config.Load(yamlFile)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if cfg.DefaultRetries != 2 {
		t.Fatalf("expected DefaultRetries=2, got %d", cfg.DefaultRetries)
	}
	if cfg.Checks[0].EffectiveRetries != 2 || cfg.Checks[2].EffectiveRetries != 0 {
		t.Fatalf("unexpected per-check retries: %+v / %+v", cfg.Checks[0].EffectiveRetries, cfg.Checks[2].EffectiveRetries)
	}

	// Flaky check should recover on attempt 3 with Passed=true
	rFlaky := checker.Run(ctx, cfg.Checks[0])
	if !rFlaky.Passed || rFlaky.Attempts != 3 || flakyHits.Load() != 3 {
		t.Fatalf("expected flaky check to pass on attempt 3, got passed=%t attempts=%d hits=%d err=%q",
			rFlaky.Passed, rFlaky.Attempts, flakyHits.Load(), rFlaky.ErrorMessage)
	}

	// Hard-down check should fail after 3 attempts with confirmation message
	rDown := checker.Run(ctx, cfg.Checks[1])
	if rDown.Passed || rDown.Attempts != 3 || !strings.Contains(rDown.ErrorMessage, "confirmed after 3 attempts") {
		t.Fatalf("expected hard-down check to fail after 3 attempts, got passed=%t attempts=%d err=%q",
			rDown.Passed, rDown.Attempts, rDown.ErrorMessage)
	}

	// retries: 0 check should stop after 1 attempt
	before := downHits.Load()
	rNoRetry := checker.Run(ctx, cfg.Checks[2])
	if rNoRetry.Passed || rNoRetry.Attempts != 1 || downHits.Load()-before != 1 {
		t.Fatalf("expected retries=0 to run exactly 1 attempt, got passed=%t attempts=%d deltaHits=%d",
			rNoRetry.Passed, rNoRetry.Attempts, downHits.Load()-before)
	}
}

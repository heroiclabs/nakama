// Copyright 2026 The Nakama Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package social

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"
)

const googleCertsURL = "https://www.googleapis.com/oauth2/v1/certs"

func testGoogleCertPEM(t *testing.T, key *rsa.PrivateKey, notBefore, notAfter time.Time) string {
	t.Helper()

	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-google-oauth-cert"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func testGoogleIDToken(t *testing.T, key *rsa.PrivateKey) string {
	t.Helper()

	now := time.Now().UTC()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": "https://accounts.google.com",
		"sub": "synthetic-google-subject",
		"aud": "test-client.apps.googleusercontent.com",
		"iat": now.Unix(),
		"exp": now.Add(10 * time.Minute).Unix(),
	})
	token.Header["kid"] = "test-key"

	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func testGoogleCertsTransport(t *testing.T, certs map[string]string, cacheControl string, requests *int) roundTripFunc {
	t.Helper()

	payload, err := json.Marshal(certs)
	if err != nil {
		t.Fatal(err)
	}

	return func(request *http.Request) (*http.Response, error) {
		if got := request.URL.String(); got != googleCertsURL {
			t.Fatalf("unexpected HTTP request: %s", got)
		}
		*requests++

		header := http.Header{"Content-Type": []string{"application/json"}}
		if cacheControl != "" {
			header.Set("Cache-Control", cacheControl)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(bytes.NewReader(payload)),
			Request:    request,
		}, nil
	}
}

func TestCheckGoogleTokenSchedulesCertRefreshFromCacheControl(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	certs := map[string]string{
		"test-key": testGoogleCertPEM(t, key, now.Add(-time.Hour), now.Add(24*time.Hour)),
	}

	var requests int
	client := NewClient(zap.NewNop(), time.Second, nil)
	client.client = &http.Client{Transport: testGoogleCertsTransport(t, certs, "public, max-age=600", &requests)}

	before := time.Now().UTC().Unix()
	if _, err := client.CheckGoogleToken(context.Background(), testGoogleIDToken(t, key)); err != nil {
		t.Fatalf("valid Google ID token was rejected: %v", err)
	}
	after := time.Now().UTC().Unix()

	if requests != 1 {
		t.Fatalf("unexpected google cert requests: got %d, want 1", requests)
	}
	got := client.googleCertsRefreshAt
	if got < before+595 || got > after+605 {
		t.Fatalf("google cert refresh time = %d, want about now + 600s from Cache-Control max-age (cert expires at %d)", got, now.Add(24*time.Hour).Unix())
	}

	// A token verified before the refresh deadline must keep using the cached certs.
	if _, err := client.CheckGoogleToken(context.Background(), testGoogleIDToken(t, key)); err != nil {
		t.Fatalf("valid Google ID token was rejected while certs were cached: %v", err)
	}
	if requests != 1 {
		t.Fatalf("google certs were fetched %d times before the cache expired, want 1", requests)
	}
}

func TestCheckGoogleTokenGoogleCertsFallBackToCertExpiry(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	notAfter := now.Add(24 * time.Hour)
	certs := map[string]string{
		"test-key": testGoogleCertPEM(t, key, now.Add(-time.Hour), notAfter),
	}

	var requests int
	client := NewClient(zap.NewNop(), time.Second, nil)
	client.client = &http.Client{Transport: testGoogleCertsTransport(t, certs, "", &requests)}

	if _, err := client.CheckGoogleToken(context.Background(), testGoogleIDToken(t, key)); err != nil {
		t.Fatalf("valid Google ID token was rejected: %v", err)
	}

	want := notAfter.Unix() - 3600
	got := client.googleCertsRefreshAt
	if got < want-2 || got > want+2 {
		t.Fatalf("google cert refresh time = %d, want %d from the soonest certificate expiry", got, want)
	}
}

func TestCheckGoogleTokenGoogleCertsRefreshNeverOutlivesExpiringCert(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	notAfter := now.Add(2 * time.Hour)
	certs := map[string]string{
		"test-key": testGoogleCertPEM(t, key, now.Add(-time.Hour), notAfter),
	}

	var requests int
	client := NewClient(zap.NewNop(), time.Second, nil)
	client.client = &http.Client{Transport: testGoogleCertsTransport(t, certs, "public, max-age=31536000", &requests)}

	if _, err := client.CheckGoogleToken(context.Background(), testGoogleIDToken(t, key)); err != nil {
		t.Fatalf("valid Google ID token was rejected: %v", err)
	}

	want := notAfter.Unix() - 3600
	got := client.googleCertsRefreshAt
	if got < want-2 || got > want+2 {
		t.Fatalf("google cert refresh time = %d, want %d bounded by the soonest certificate expiry", got, want)
	}
}

func TestParseCacheControlMaxAge(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header string
		want   time.Duration
		ok     bool
	}{
		{name: "google response", header: "public, max-age=23684", want: 23684 * time.Second, ok: true},
		{name: "case insensitive", header: "Public, Max-Age=120", want: 120 * time.Second, ok: true},
		{name: "quoted value", header: "max-age=\"60\"", want: 60 * time.Second, ok: true},
		{name: "zero", header: "no-cache, max-age=0", want: 0, ok: true},
		{name: "no max-age", header: "public, no-cache", ok: false},
		{name: "invalid value", header: "public, max-age=soon", ok: false},
		{name: "negative value", header: "public, max-age=-1", ok: false},
		{name: "empty", header: "", ok: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{}
			if tc.header != "" {
				header.Set("Cache-Control", tc.header)
			}
			got, ok := parseCacheControlMaxAge(header)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("parseCacheControlMaxAge(%q) = (%v, %v), want (%v, %v)", tc.header, got, ok, tc.want, tc.ok)
			}
		})
	}

	t.Run("multiple header values", func(t *testing.T) {
		header := http.Header{"Cache-Control": []string{"public", "max-age=42"}}
		got, ok := parseCacheControlMaxAge(header)
		if !ok || got != 42*time.Second {
			t.Fatalf("parseCacheControlMaxAge(multiple headers) = (%v, %v), want (42s, true)", got, ok)
		}
	})
}

// Copyright 2026 The Nakama Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func TestParseArgsGoogleAuthClientIDs(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(configPath, []byte("google_auth:\n  client_ids:\n    - yaml-web-client\n    - yaml-mobile-client\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	config := ParseArgs(zap.NewNop(), []string{"nakama", "--config", configPath})
	if got, want := config.GetGoogleAuth().ClientIDs, []string{"yaml-web-client", "yaml-mobile-client"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected Google client IDs loaded from YAML: got %v, want %v", got, want)
	}

	config = ParseArgs(zap.NewNop(), []string{
		"nakama",
		"--config", configPath,
		"--google_auth.client_ids", "cli-web-client",
		"--google_auth.client_ids", "cli-mobile-client",
	})
	if got, want := config.GetGoogleAuth().ClientIDs, []string{"cli-web-client", "cli-mobile-client"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected Google client IDs loaded from command line: got %v, want %v", got, want)
	}
}

func TestParseArgsGoogleAuthCredentialsJSONWithoutRedirectURIs(t *testing.T) {
	config := ParseArgs(zap.NewNop(), []string{"nakama", "--google_auth.credentials_json", `{"web":{"client_id":"web-client"}}`})
	cnf := config.GetGoogleAuth().OAuthConfig
	if cnf == nil || cnf.ClientID != "web-client" || cnf.RedirectURL != "" {
		t.Fatalf("unexpected Google OAuth config: %+v", cnf)
	}
}

func TestGoogleAuthConfigCloneCopiesClientIDs(t *testing.T) {
	config := &GoogleAuthConfig{ClientIDs: []string{"web-client", "mobile-client"}}
	clone := config.Clone()
	clone.ClientIDs[0] = "changed-client"

	if got, want := config.ClientIDs[0], "web-client"; got != want {
		t.Fatalf("clone changed the source Google client IDs: got %q, want %q", got, want)
	}
}

func TestParseArgsInsecureDefaults(t *testing.T) {
	if ParseArgs(zap.NewNop(), []string{"nakama"}).GetInsecureDefaults() {
		t.Fatal("insecure_defaults must be disabled by default")
	}
	if !ParseArgs(zap.NewNop(), []string{"nakama", "--insecure_defaults"}).GetInsecureDefaults() {
		t.Fatal("expected --insecure_defaults to enable insecure defaults")
	}

	configPath := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(configPath, []byte("insecure_defaults: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !ParseArgs(zap.NewNop(), []string{"nakama", "--config", configPath}).GetInsecureDefaults() {
		t.Fatal("expected insecure_defaults to be loaded from YAML")
	}
}

func TestValidateConfigInsecureDefaultSecrets(t *testing.T) {
	// Fatal logs panic instead of exiting, so the refusal to start can be observed.
	logger := zap.New(zapcore.NewNopCore(), zap.WithFatalHook(zapcore.WriteThenPanic))
	validate := func(c Config) (warnings map[string]string, refused bool) {
		defer func() {
			if recover() != nil {
				refused = true
			}
		}()
		return ValidateConfig(logger, c), false
	}

	secretParams := []string{
		"console.password",
		"console.signing_key",
		"socket.server_key",
		"session.encryption_key",
		"session.refresh_encryption_key",
		"runtime.http_key",
	}

	t.Run("default secrets are refused", func(t *testing.T) {
		if _, refused := validate(NewConfig(logger)); !refused {
			t.Fatal("expected the server to refuse to start with default secrets")
		}
	})

	t.Run("one default secret is refused", func(t *testing.T) {
		c := configWithSecrets(logger)
		c.Session.EncryptionKey = "defaultencryptionkey"
		if _, refused := validate(c); !refused {
			t.Fatal("expected the server to refuse to start with the default session encryption key")
		}
	})

	t.Run("default secrets are allowed with insecure_defaults", func(t *testing.T) {
		c := NewConfig(logger)
		c.InsecureDefaults = true
		warnings, refused := validate(c)
		if refused {
			t.Fatal("expected the server to start with insecure_defaults enabled")
		}
		for _, param := range secretParams {
			if _, found := warnings[param]; !found {
				t.Fatalf("expected a config warning for %s", param)
			}
		}
	})

	t.Run("changed secrets are accepted", func(t *testing.T) {
		warnings, refused := validate(configWithSecrets(logger))
		if refused {
			t.Fatal("expected the server to start with changed secrets")
		}
		for _, param := range secretParams {
			if _, found := warnings[param]; found {
				t.Fatalf("unexpected config warning for %s", param)
			}
		}
	})
}

func configWithSecrets(logger *zap.Logger) *config {
	c := NewConfig(logger)
	c.Console.Password = "test-console-password"
	c.Console.SigningKey = "test-console-signing-key"
	c.Socket.ServerKey = "test-server-key"
	c.Session.EncryptionKey = "test-encryption-key"
	c.Session.RefreshEncryptionKey = "test-refresh-encryption-key"
	c.Runtime.HTTPKey = "test-http-key"
	return c
}

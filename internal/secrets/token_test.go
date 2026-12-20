package secrets

import (
	"context"
	"encoding/base64"
	"errors"
	"hash/crc32"
	"strings"
	"testing"

	"google.golang.org/api/secretmanager/v1"
)

func payload(data string) *secretmanager.AccessSecretVersionResponse {
	return &secretmanager.AccessSecretVersionResponse{Payload: &secretmanager.SecretPayload{Data: base64.StdEncoding.EncodeToString([]byte(data)), DataCrc32c: int64(crc32.Checksum([]byte(data), crc32.MakeTable(crc32.Castagnoli)))}}
}

func TestTokenLoadingAndRedaction(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response *secretmanager.AccessSecretVersionResponse
		err      error
		want     string
	}{
		{"valid", payload("dummy-token\n"), nil, "dummy-token"},
		{"denied", nil, errors.New("sensitive-token"), ""},
		{"missing", nil, nil, ""},
		{"no payload", &secretmanager.AccessSecretVersionResponse{}, nil, ""},
		{"encoding", &secretmanager.AccessSecretVersionResponse{Payload: &secretmanager.SecretPayload{Data: "%"}}, nil, ""},
		{"checksum", &secretmanager.AccessSecretVersionResponse{Payload: &secretmanager.SecretPayload{Data: "ZHVtbXk="}}, nil, ""},
		{"empty", payload("  \n"), nil, ""},
		{"multiline", payload("dummy\ntoken"), nil, ""},
		{"oversize", payload(strings.Repeat("x", 65537)), nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token, err := load(context.Background(), "projects/p/secrets/token/versions/1", func(_ context.Context, name string) (*secretmanager.AccessSecretVersionResponse, error) {
				if name != "projects/p/secrets/token/versions/1" {
					t.Fatal("wrong version")
				}
				return tc.response, tc.err
			})
			if token != tc.want || (err == nil) != (tc.want != "") {
				t.Fatalf("wrong result: token present=%v err=%v", token != "", err)
			}
			if err != nil && strings.Contains(err.Error(), "sensitive-token") {
				t.Fatal("secret leaked")
			}
		})
	}
}

func TestVersionValidation(t *testing.T) {
	for _, name := range []string{"projects/p/secrets/token/versions/1", "projects/123/secrets/github_token/versions/latest"} {
		if !ValidVersion(name) {
			t.Fatal("valid version rejected")
		}
	}
	for _, name := range []string{"", "token", "projects/p/secrets/token", "projects/p/secrets/token/versions/0", "projects/p/secrets/token/versions/1?x=1"} {
		if ValidVersion(name) {
			t.Fatal("invalid version accepted")
		}
	}
	if _, err := LoadToken(context.Background(), "invalid", ""); err == nil {
		t.Fatal("invalid name loaded")
	}
	if _, err := LoadSecret(context.Background(), "invalid", ""); err == nil {
		t.Fatal("invalid name loaded")
	}
}

func TestRawSecretAcceptsMultilinePEM(t *testing.T) {
	pemText := "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n-----END RSA PRIVATE KEY-----\n"
	for _, tc := range []struct {
		name     string
		response *secretmanager.AccessSecretVersionResponse
		err      error
		want     string
	}{
		{"pem", payload(pemText), nil, pemText},
		{"denied", nil, errors.New(pemText), ""},
		{"missing", nil, nil, ""},
		{"no payload", &secretmanager.AccessSecretVersionResponse{}, nil, ""},
		{"encoding", &secretmanager.AccessSecretVersionResponse{Payload: &secretmanager.SecretPayload{Data: "%"}}, nil, ""},
		{"checksum", &secretmanager.AccessSecretVersionResponse{Payload: &secretmanager.SecretPayload{Data: base64.StdEncoding.EncodeToString([]byte(pemText))}}, nil, ""},
		{"empty", payload(""), nil, ""},
		{"oversize", payload(strings.Repeat("x", 65537)), nil, ""},
		{"encoded oversize", &secretmanager.AccessSecretVersionResponse{Payload: &secretmanager.SecretPayload{Data: strings.Repeat("A", 90<<10+1)}}, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := loadSecret(context.Background(), "projects/p/secrets/app-key/versions/latest", func(_ context.Context, name string) (*secretmanager.AccessSecretVersionResponse, error) {
				if name != "projects/p/secrets/app-key/versions/latest" {
					t.Fatal("wrong version")
				}
				return tc.response, tc.err
			})
			if string(got) != tc.want || (err == nil) != (tc.want != "") {
				t.Fatalf("wrong result: len=%d err=%v", len(got), err)
			}
			if err != nil && (strings.Contains(err.Error(), "BEGIN") || strings.Contains(err.Error(), "MIIE")) {
				t.Fatal("secret leaked")
			}
		})
	}
	if _, err := load(context.Background(), "projects/p/secrets/app-key/versions/latest", func(context.Context, string) (*secretmanager.AccessSecretVersionResponse, error) {
		return payload(pemText), nil
	}); err == nil {
		t.Fatal("token loader accepted a multi-line PEM")
	}
}

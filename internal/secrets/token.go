// Package secrets loads credentials without exposing secret payloads.
package secrets

import (
	"context"
	"encoding/base64"
	"fmt"
	"hash/crc32"
	"regexp"
	"strings"
	"time"

	"google.golang.org/api/option"
	"google.golang.org/api/secretmanager/v1"
)

var versionName = regexp.MustCompile(`^projects/[A-Za-z0-9-]+/secrets/[A-Za-z0-9_-]+/versions/([1-9][0-9]*|latest)$`)

func ValidVersion(name string) bool { return versionName.MatchString(name) }

// LoadToken uses ADC or an explicit Google credentials file. Credentials are
// loaded once, bounded, checksum verified, and never written to disk.
func LoadToken(ctx context.Context, name, credentialsFile string) (string, error) {
	if !ValidVersion(name) {
		return "", fmt.Errorf("invalid secret version resource name")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	service, err := secretClient(ctx, credentialsFile)
	if err != nil {
		return "", err
	}
	return load(ctx, name, func(ctx context.Context, name string) (*secretmanager.AccessSecretVersionResponse, error) {
		return service.Projects.Secrets.Versions.Access(name).Context(ctx).Do()
	})
}

// LoadSecret reads one Secret Manager version as raw bytes. The payload is
// bounded and checksum verified, and errors never include it. Unlike LoadToken,
// the bytes may contain newlines, which a PEM private key requires.
func LoadSecret(ctx context.Context, name, credentialsFile string) ([]byte, error) {
	if !ValidVersion(name) {
		return nil, fmt.Errorf("invalid secret version resource name")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	service, err := secretClient(ctx, credentialsFile)
	if err != nil {
		return nil, err
	}
	return loadSecret(ctx, name, func(ctx context.Context, name string) (*secretmanager.AccessSecretVersionResponse, error) {
		return service.Projects.Secrets.Versions.Access(name).Context(ctx).Do()
	})
}

func secretClient(ctx context.Context, credentialsFile string) (*secretmanager.Service, error) {
	var opts []option.ClientOption
	if credentialsFile != "" {
		opts = append(opts, option.WithCredentialsFile(credentialsFile))
	}
	service, err := secretmanager.NewService(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("cannot initialize Secret Manager credentials")
	}
	return service, nil
}

func load(ctx context.Context, name string, access func(context.Context, string) (*secretmanager.AccessSecretVersionResponse, error)) (string, error) {
	data, err := decodePayload(ctx, name, access, "token secret")
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if token == "" || len(token) > 64<<10 {
		return "", fmt.Errorf("token secret is empty or exceeds limit")
	}
	for _, c := range token {
		if c < 33 || c > 126 {
			return "", fmt.Errorf("token secret must contain a single ASCII token")
		}
	}
	return token, nil
}

func loadSecret(ctx context.Context, name string, access func(context.Context, string) (*secretmanager.AccessSecretVersionResponse, error)) ([]byte, error) {
	data, err := decodePayload(ctx, name, access, "secret")
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > 64<<10 {
		return nil, fmt.Errorf("secret is empty or exceeds limit")
	}
	return data, nil
}

func decodePayload(ctx context.Context, name string, access func(context.Context, string) (*secretmanager.AccessSecretVersionResponse, error), label string) ([]byte, error) {
	response, err := access(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("cannot access %s version; check credentials and Secret Accessor permission", label)
	}
	if response == nil || response.Payload == nil {
		return nil, fmt.Errorf("%s has no payload", label)
	}
	if len(response.Payload.Data) > 90<<10 {
		return nil, fmt.Errorf("%s exceeds limit", label)
	}
	data, err := base64.StdEncoding.DecodeString(response.Payload.Data)
	if err != nil {
		return nil, fmt.Errorf("%s encoding is invalid", label)
	}
	if int64(crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli))) != response.Payload.DataCrc32c {
		return nil, fmt.Errorf("%s checksum mismatch", label)
	}
	return data, nil
}

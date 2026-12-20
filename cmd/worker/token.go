package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/jbrisbin/pairwithme/internal/secrets"
)

const maxTokenBytes = 4096

func loadToken(ctx context.Context, secret, file, credentialsFile string) (string, error) {
	if secret == "" {
		f, err := os.Open(file)
		if err != nil {
			return "", fmt.Errorf("opening Ollama token file: %w", err)
		}
		defer f.Close()
		raw, err := io.ReadAll(io.LimitReader(f, maxTokenBytes+1))
		if err != nil {
			return "", fmt.Errorf("reading Ollama token file: %w", err)
		}
		return bearerToken(raw)
	}

	raw, err := secrets.LoadSecret(ctx, secret, credentialsFile)
	if err != nil {
		return "", err
	}
	return bearerToken(raw)
}

func bearerToken(raw []byte) (string, error) {
	token := strings.TrimSpace(string(raw))
	if len(raw) > maxTokenBytes || token == "" || strings.ContainsFunc(token, func(r rune) bool {
		return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~+/=", r)
	}) {
		return "", errors.New("Ollama token must contain one valid bearer token")
	}
	return token, nil
}

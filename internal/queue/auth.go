package queue

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
)

const SignatureAttribute = "pairwithme-signature-v1"

// Authenticator binds the exact CloudEvent bytes to this webhook/worker pair.
// Credentials are independent of the GitHub signing secret and broker IAM.
type Authenticator struct{ key []byte }

func LoadAuthenticator(path string) (Authenticator, error) {
	key, err := os.ReadFile(path)
	if err != nil || len(key) != 32 {
		return Authenticator{}, errors.New("command key file must contain exactly 32 random bytes")
	}
	return Authenticator{key: key}, nil
}

func (a Authenticator) Signature(data []byte) string {
	mac := hmac.New(sha256.New, a.key)
	mac.Write([]byte(SignatureAttribute + "\x00"))
	mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil))
}

func (a Authenticator) Require(handle func(context.Context, Message)) func(context.Context, Message) {
	return func(ctx context.Context, m Message) {
		if len(a.key) != 32 || !hmac.Equal([]byte(m.Attributes[SignatureAttribute]), []byte(a.Signature(m.Data))) {
			slog.WarnContext(ctx, "ignored unauthenticated queue event")
			m.Ack()
			return
		}
		handle(ctx, m)
	}
}

package github

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// appTokens mints and caches GitHub App installation tokens. Tokens stay in
// memory. A failed refresh keeps an unexpired token. Drop forgets one installation.
type appTokens struct {
	appID           int64
	repositoryID    int64 // immutable per token cache
	readPermission  string
	publication     bool // scoped to Contents write and Pull requests write
	reviewReactions bool // scoped to Pull requests write
	key             *rsa.PrivateKey
	http            *http.Client
	base            string
	now             func() time.Time

	mu       sync.Mutex
	cache    map[int64]cachedInstallationToken
	inflight map[int64]chan struct{}
}

type cachedInstallationToken struct {
	token  string
	expiry time.Time
}

func parseAppKey(raw []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("github app private key is not PEM")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("github app private key is not PKCS1 or PKCS8")
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("github app private key is not RSA")
	}
	return key, nil
}

func newAppTokens(appID, repositoryID int64, raw []byte) (*appTokens, error) {
	if appID <= 0 {
		return nil, fmt.Errorf("--github.app-id must be positive")
	}
	key, err := parseAppKey(raw)
	if err != nil {
		return nil, err
	}
	tokens := &appTokens{
		appID:        appID,
		repositoryID: repositoryID,
		key:          key,
		http:         &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		base:         "https://api.github.com",
		now:          time.Now,
		cache:        map[int64]cachedInstallationToken{},
		inflight:     make(map[int64]chan struct{}),
	}
	return tokens, nil
}

func (a *appTokens) signJWT(now time.Time) (string, error) {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	iat := now.Add(-30 * time.Second).Unix()
	exp := now.Add(8 * time.Minute).Unix()
	payload := fmt.Sprintf(`{"iat":%d,"exp":%d,"iss":%d}`, iat, exp, a.appID)
	body := header + "." + base64.RawURLEncoding.EncodeToString([]byte(payload))
	sum := sha256.Sum256([]byte(body))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("sign github app jwt")
	}
	return body + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// Token returns a cached installation token, minting or refreshing when the
// remaining life is under five minutes. One mint runs at a time per installation.
func (a *appTokens) Token(ctx context.Context, installationID int64) (string, error) {
	if installationID <= 0 {
		return "", &Error{Kind: "installation_required"}
	}
	a.mu.Lock()
	if tok, ok := a.cache[installationID]; ok && a.now().Add(5*time.Minute).Before(tok.expiry) {
		a.mu.Unlock()
		return tok.token, nil
	}
	if ch, ok := a.inflight[installationID]; ok {
		a.mu.Unlock()
		select {
		case <-ch:
			return a.Token(ctx, installationID)
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	done := make(chan struct{})
	a.inflight[installationID] = done
	previous, hadPrevious := a.cache[installationID]
	a.mu.Unlock()
	token, expiry, err := a.mint(ctx, installationID)
	a.mu.Lock()
	if err != nil {
		if hadPrevious && a.now().Before(previous.expiry) {
			token, err = previous.token, nil
		}
	} else {
		a.cache[installationID] = cachedInstallationToken{token: token, expiry: expiry}
	}
	close(done)
	delete(a.inflight, installationID)
	a.mu.Unlock()
	return token, err
}

// Drop forgets a cached token so the next use mints again.
func (a *appTokens) Drop(installationID int64) {
	a.mu.Lock()
	delete(a.cache, installationID)
	a.mu.Unlock()
}

func (a *appTokens) mint(ctx context.Context, installationID int64) (string, time.Time, error) {
	if a.repositoryID <= 0 {
		return "", time.Time{}, &Error{Kind: "repository_required"}
	}
	permissions := map[string]string{"issues": "write"}
	if a.publication {
		permissions = map[string]string{"contents": "write", "pull_requests": "write"}
	} else if a.reviewReactions {
		permissions = map[string]string{"pull_requests": "write"}
	} else if a.readPermission == readRepositorySearch {
		permissions = map[string]string{"issues": "read", "pull_requests": "read"}
	} else if a.readPermission != "" {
		permissions = map[string]string{a.readPermission: "read"}
	}
	scope, err := json.Marshal(map[string]any{"repository_ids": []int64{a.repositoryID}, "permissions": permissions})
	if err != nil {
		return "", time.Time{}, err
	}
	jwt, err := a.signJWT(a.now())
	if err != nil {
		return "", time.Time{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.base+"/app/installations/"+strconv.FormatInt(installationID, 10)+"/access_tokens", bytes.NewReader(scope))
	if err != nil {
		return "", time.Time{}, &Error{Kind: "app_token_request"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "pairwithme")
	if err := chargeReferenceRequest(ctx); err != nil {
		return "", time.Time{}, err
	}
	res, err := a.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", time.Time{}, ctx.Err()
		}
		return "", time.Time{}, &Error{Kind: "app_token_transport"}
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusCreated && res.StatusCode != http.StatusOK {
		return "", time.Time{}, &Error{Kind: "app_token_http", Status: res.StatusCode}
	}
	body, err := readResponse(ctx, res.Body, 1<<20)
	if err != nil {
		if referenceBudgetFrom(ctx) != nil {
			return "", time.Time{}, err
		}
		return "", time.Time{}, &Error{Kind: "app_token_response"}
	}
	var payload struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if json.Unmarshal(body, &payload) != nil || payload.Token == "" || payload.ExpiresAt.IsZero() {
		return "", time.Time{}, &Error{Kind: "app_token_response"}
	}
	return payload.Token, payload.ExpiresAt, nil
}

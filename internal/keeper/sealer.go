package keeper

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Sealer encrypts the chain secret before it is stored, and decrypts it when
// the keeper starts. The sealed form names its sealer ("local:v1:…",
// "vault:v1:…"), so a game sealed by one is never handed to another.
type Sealer interface {
	Seal(ctx context.Context, plaintext []byte) (string, error)
	Open(ctx context.Context, sealed string) ([]byte, error)
	String() string // for logs; never includes key material
}

// ErrUnavailable marks a sealer error worth retrying: Vault unreachable,
// sealed or overloaded.
var ErrUnavailable = errors.New("keeper: KMS unavailable")

// ---------------------------------------------------------------- local

const localPrefix = "local:v1:"

// localAAD binds local ciphertexts to their purpose, so one sealed with the
// same key for something else does not open as a chain secret.
var localAAD = []byte("crashgame chain secret")

// NewLocalSealer seals with AES-256-GCM under key, which must be 32 bytes.
// It keeps the secret out of the database, its dumps and its backups, but
// the key is only as safe as the file or variable it comes from: use Vault
// in production.
func NewLocalSealer(key []byte) (Sealer, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("keeper: local key must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &localSealer{aead: aead}, nil
}

// ParseLocalKey decodes a local key written as 64 hex characters.
func ParseLocalKey(s string) ([]byte, error) {
	key, err := hex.DecodeString(strings.TrimSpace(s))
	if err != nil || len(key) != 32 {
		return nil, errors.New("keeper: the local key must be 64 hex characters (32 bytes), e.g. from `openssl rand -hex 32`")
	}
	return key, nil
}

// NewLocalKey returns a fresh random local key, hex encoded.
func NewLocalKey() string {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	return hex.EncodeToString(key)
}

type localSealer struct{ aead cipher.AEAD }

func (l *localSealer) String() string { return "local key" }

func (l *localSealer) Seal(_ context.Context, plaintext []byte) (string, error) {
	nonce := make([]byte, l.aead.NonceSize())
	_, _ = rand.Read(nonce)
	ct := l.aead.Seal(nonce, nonce, plaintext, localAAD)
	return localPrefix + base64.RawStdEncoding.EncodeToString(ct), nil
}

func (l *localSealer) Open(_ context.Context, sealed string) ([]byte, error) {
	enc, ok := strings.CutPrefix(sealed, localPrefix)
	if !ok {
		return nil, fmt.Errorf("keeper: the secret was not sealed with a local key (it starts %q); use the KMS it was sealed with", prefixOf(sealed))
	}
	ct, err := base64.RawStdEncoding.DecodeString(enc)
	if err != nil || len(ct) < l.aead.NonceSize() {
		return nil, errors.New("keeper: sealed secret is malformed")
	}
	n := l.aead.NonceSize()
	pt, err := l.aead.Open(nil, ct[:n], ct[n:], localAAD)
	if err != nil {
		return nil, errors.New("keeper: the local key does not open the sealed secret; is it the key the game was created with?")
	}
	return pt, nil
}

// ---------------------------------------------------------------- vault

// VaultConfig locates a Vault Transit key. The token needs only "update" on
// <mount>/encrypt/<key> and <mount>/decrypt/<key>.
type VaultConfig struct {
	Addr      string // e.g. https://vault.internal:8200
	Token     string
	Mount     string // the transit engine's mount, usually "transit"
	Key       string // the transit key's name
	Namespace string // Vault Enterprise / HCP namespace; usually empty
}

// NewVaultSealer seals through Vault's Transit engine: the key never leaves
// Vault, and every seal and open is in Vault's audit log.
func NewVaultSealer(c VaultConfig) (Sealer, error) {
	u, err := url.Parse(c.Addr)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("keeper: vault address %q is not a URL", c.Addr)
	}
	switch {
	case c.Token == "":
		return nil, errors.New("keeper: vault token is required (keeper.vault.token, or $VAULT_TOKEN)")
	case c.Mount == "" || c.Key == "":
		return nil, errors.New("keeper: vault mount and key are required")
	}
	c.Addr = strings.TrimRight(c.Addr, "/")
	c.Mount = strings.Trim(c.Mount, "/")
	return &vaultSealer{c: c, http: &http.Client{Timeout: 10 * time.Second}}, nil
}

type vaultSealer struct {
	c    VaultConfig
	http *http.Client
}

func (v *vaultSealer) String() string {
	return fmt.Sprintf("vault transit key %s/%s at %s", v.c.Mount, v.c.Key, v.c.Addr)
}

func (v *vaultSealer) Seal(ctx context.Context, plaintext []byte) (string, error) {
	var out struct {
		Ciphertext string `json:"ciphertext"`
	}
	err := v.call(ctx, "encrypt", map[string]string{"plaintext": base64.StdEncoding.EncodeToString(plaintext)}, &out)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(out.Ciphertext, "vault:") {
		return "", errors.New("keeper: vault returned no ciphertext")
	}
	return out.Ciphertext, nil
}

func (v *vaultSealer) Open(ctx context.Context, sealed string) ([]byte, error) {
	if !strings.HasPrefix(sealed, "vault:") {
		return nil, fmt.Errorf("keeper: the secret was not sealed by Vault (it starts %q); use the KMS it was sealed with", prefixOf(sealed))
	}
	var out struct {
		Plaintext string `json:"plaintext"`
	}
	if err := v.call(ctx, "decrypt", map[string]string{"ciphertext": sealed}, &out); err != nil {
		return nil, err
	}
	pt, err := base64.StdEncoding.DecodeString(out.Plaintext)
	if err != nil {
		return nil, errors.New("keeper: vault returned malformed plaintext")
	}
	return pt, nil
}

func (v *vaultSealer) call(ctx context.Context, op string, body map[string]string, out any) error {
	b, _ := json.Marshal(body)
	u := fmt.Sprintf("%s/v1/%s/%s/%s", v.c.Addr, v.c.Mount, op, url.PathEscape(v.c.Key))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Vault-Token", v.c.Token)
	if v.c.Namespace != "" {
		req.Header.Set("X-Vault-Namespace", v.c.Namespace)
	}
	resp, err := v.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: vault %s: %v", ErrUnavailable, op, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var parsed struct {
		Data   json.RawMessage `json:"data"`
		Errors []string        `json:"errors"`
	}
	_ = json.Unmarshal(raw, &parsed)
	if resp.StatusCode != http.StatusOK {
		msg := strings.Join(parsed.Errors, "; ")
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		err := fmt.Errorf("keeper: vault %s: %d: %s", op, resp.StatusCode, msg)
		switch {
		case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500: // 503: sealed or standby
			return fmt.Errorf("%w: %v", ErrUnavailable, err)
		case resp.StatusCode == http.StatusForbidden:
			return fmt.Errorf("%w (check that the token may use %s/%s/%s)", err, v.c.Mount, op, v.c.Key)
		}
		return err
	}
	if err := json.Unmarshal(parsed.Data, out); err != nil {
		return fmt.Errorf("keeper: vault %s: unexpected reply", op)
	}
	return nil
}

// prefixOf shows a sealed value's scheme, never its body.
func prefixOf(sealed string) string {
	if i := strings.LastIndexByte(sealed, ':'); i > 0 && i < 16 {
		return sealed[:i+1]
	}
	return ""
}

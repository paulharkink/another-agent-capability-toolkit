// Package approval coordinates authenticated user verification through native helpers.
package approval

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	Path          = "/v1/approvals"
	HelperPath    = "/v1/approval-helper"
	maxBody       = 16 << 10
	maxHelpers    = 32
	maxPending    = 64
	maxStored     = 2048
	maxFrameAge   = 30 * time.Second
	clockSkew     = 5 * time.Second
	leaseDuration = 12 * time.Second
	retention     = 15 * time.Minute
)

type Outcome string

const (
	Pending          Outcome = "pending"
	Approved         Outcome = "ack"
	Denied           Outcome = "nack"
	Failed           Outcome = "failed"
	Unavailable      Outcome = "unavailable"
	Cancelled        Outcome = "cancelled"
	TimedOut         Outcome = "timeout"
	IdentityMismatch Outcome = "identity_mismatch"
)

type Request struct {
	ID          string `json:"id"`
	Description string `json:"description"`
	Digest      string `json:"digest,omitempty"`
}

type Disconnect struct {
	Helper    string   `json:"helper"`
	Remaining []string `json:"remaining"`
	Reason    Outcome  `json:"reason,omitempty"`
}

type Snapshot struct {
	Digest   string       `json:"digest,omitempty"`
	ID       string       `json:"id"`
	Outcome  Outcome      `json:"outcome"`
	Revision uint64       `json:"revision"`
	Updates  []Disconnect `json:"updates,omitempty"`
}

type Peer struct {
	Label string
	Key   ed25519.PublicKey
}

type Target struct {
	URL   string
	Label string
	Key   ed25519.PublicKey
}

func KeyID(key ed25519.PublicKey) string {
	digest := sha256.Sum256(key)
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

// NewRequestID encodes the request creation time and 128 bits of randomness.
func NewRequestID() string {
	token := make([]byte, 24)
	binary.BigEndian.PutUint64(token, uint64(time.Now().Unix()))
	_, _ = rand.Read(token[8:])
	return base64.RawURLEncoding.EncodeToString(token)
}

func randomID() string {
	token := make([]byte, 24)
	_, _ = rand.Read(token)
	return base64.RawURLEncoding.EncodeToString(token)
}

func validID(value string) bool {
	_, ok := decodeID(value)
	return ok
}

func decodeID(value string) ([]byte, bool) {
	if len(value) != base64.RawURLEncoding.EncodedLen(24) {
		return nil, false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return decoded, err == nil && len(decoded) == 24
}

func validDescription(value string) bool {
	if strings.TrimSpace(value) == "" || len(value) > 1024 || !utf8.ValidString(value) || utf8.RuneCountInString(value) > 240 {
		return false
	}
	return !strings.ContainsFunc(value, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
	})
}

func validDigest(value string) bool {
	if len(value) != sha256.Size*2 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

type operation struct {
	Request
	Instance     string    `json:"instance"`
	DisplayLabel string    `json:"display_label,omitempty"`
	Created      time.Time `json:"created"`
}

func (item operation) digest() string {
	encoded, _ := json.Marshal(item)
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

type frame struct {
	Version   int        `json:"v"`
	Kind      string     `json:"kind"`
	From      string     `json:"from"`
	To        string     `json:"to"`
	Nonce     string     `json:"nonce"`
	Issued    int64      `json:"issued"`
	Expires   int64      `json:"expires"`
	Epoch     string     `json:"epoch,omitempty"`
	ID        string     `json:"id,omitempty"`
	Digest    string     `json:"digest,omitempty"`
	Operation *operation `json:"operation,omitempty"`
	Outcome   Outcome    `json:"outcome,omitempty"`
}

func newFrame(kind, to string) frame {
	now := time.Now()
	return frame{Version: 1, Kind: kind, To: to, Nonce: randomID(), Issued: now.Unix(), Expires: now.Add(maxFrameAge).Unix()}
}

// A fixed compact JWS profile (RFC 7515 and RFC 8037) avoids algorithm
// negotiation, in-band key selection and case-dependent HTTP canonicalization.
var jwsHeader = base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"EdDSA","typ":"aact-approval+jws"}`))

func (message frame) sign(key ed25519.PrivateKey) string {
	message.From = KeyID(key.Public().(ed25519.PublicKey))
	payload, _ := json.Marshal(message)
	input := jwsHeader + "." + base64.RawURLEncoding.EncodeToString(payload)
	signature := ed25519.Sign(key, []byte(input))
	return input + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func verifyFrame(raw, recipient string, lookup func(string) (Peer, bool)) (frame, Peer, error) {
	var message frame
	invalid := errors.New("invalid signed approval message")
	header, rest, ok := strings.Cut(raw, ".")
	if !ok || header != jwsHeader {
		return message, Peer{}, invalid
	}
	payload, signature, ok := strings.Cut(rest, ".")
	if !ok {
		return message, Peer{}, invalid
	}
	data, err := base64.RawURLEncoding.Strict().DecodeString(payload)
	if err != nil || decodeJSON(bytes.NewReader(data), &message) != nil {
		return message, Peer{}, invalid
	}
	now := time.Now()
	if message.Version != 1 || !validID(message.Nonce) || message.Expires-message.Issued != int64(maxFrameAge/time.Second) ||
		message.Expires <= now.Unix() || message.Issued > now.Add(clockSkew).Unix() || message.To != recipient ||
		len(message.From) != base64.RawURLEncoding.EncodedLen(sha256.Size) {
		return message, Peer{}, invalid
	}
	peer, ok := lookup(message.From)
	if !ok || len(peer.Key) != ed25519.PublicKeySize || KeyID(peer.Key) != message.From {
		return message, Peer{}, invalid
	}
	sig, err := base64.RawURLEncoding.Strict().DecodeString(signature)
	if err != nil || !ed25519.Verify(peer.Key, []byte(header+"."+payload), sig) {
		return message, Peer{}, invalid
	}
	return message, peer, nil
}

func readBody(body io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxBody+1))
	if err == nil && len(data) > maxBody {
		err = errors.New("approval message too large")
	}
	return data, err
}

func decodeJSON(reader io.Reader, destination any) error {
	dec := json.NewDecoder(reader)
	dec.DisallowUnknownFields()
	if err := dec.Decode(destination); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("unexpected trailing approval data")
	}
	return nil
}

func setBodyDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(5 * time.Second))
}

func endpoint(address, path string, httpsOnly bool) (string, error) {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "https" && (httpsOnly || parsed.Scheme != "http")) ||
		parsed.User != nil || (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return "", errors.New("invalid approval HTTP address")
	}
	parsed.Path = path
	return parsed.String(), nil
}

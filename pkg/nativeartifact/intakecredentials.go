package nativeartifact

import (
	"encoding/hex"
	"io"
	"os"
	"strings"
	"time"

	"github.com/fuseone-io/fusescope/pkg/errors"
	"github.com/fuseone-io/fusescope/pkg/valuer"
	"github.com/golang-jwt/jwt/v5"
)

const (
	// IntakeCredentialMessage is an ingest-policy OpAMP custom message type.
	IntakeCredentialMessage = "artifactCredential"
	intakeIssuer            = "fusescope-artifact-intake"
	intakeAudience          = "fusescope:internal:artifacts:v1"
	intakeTokenLifetime     = 15 * time.Minute
	maxIntakeTokenLength    = 2048
)

type IntakeCredential struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// IntakeAuthority signs collector credentials with a key held by the backend
// replicas. The OpAMP bootstrap credential cannot sign an intake credential.
type IntakeAuthority struct {
	key []byte
}

func LoadIntakeAuthority(path string) (*IntakeAuthority, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.WrapInvalidInputf(err, errors.CodeInvalidInput, "cannot read native artifact intake signing key")
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 257))
	if err != nil {
		return nil, errors.WrapInvalidInputf(err, errors.CodeInvalidInput, "cannot read native artifact intake signing key")
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(data)))
	if len(data) > 256 || err != nil || len(key) != 32 {
		return nil, errors.NewInvalidInputf(errors.CodeInvalidInput, "native artifact intake signing key must contain 32 bytes in hexadecimal")
	}
	return &IntakeAuthority{key: key}, nil
}

func (authority *IntakeAuthority) Issue(collectorID string, now time.Time) (IntakeCredential, error) {
	id, err := valuer.NewUUID(collectorID)
	if err != nil || id.IsZero() {
		return IntakeCredential{}, errors.NewInvalidInputf(errors.CodeInvalidInput, "invalid collector instance UID for artifact intake")
	}
	now = now.UTC().Truncate(time.Second)
	expires := now.Add(intakeTokenLifetime)
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		Issuer: intakeIssuer, Audience: jwt.ClaimStrings{intakeAudience}, Subject: id.StringValue(),
		IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(expires),
	}).SignedString(authority.key)
	if err != nil {
		return IntakeCredential{}, err
	}
	return IntakeCredential{Token: token, ExpiresAt: expires}, nil
}

func (authority *IntakeAuthority) verify(header string, now time.Time) (valuer.UUID, error) {
	denied := errors.NewUnauthenticatedf(errors.CodeUnauthenticated, "collector credential not authorized")
	scheme, raw, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || len(raw) == 0 || len(raw) > maxIntakeTokenLength {
		return valuer.UUID{}, denied
	}

	var claims jwt.RegisteredClaims
	_, err := jwt.ParseWithClaims(raw, &claims, func(*jwt.Token) (any, error) {
		return authority.key, nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithIssuer(intakeIssuer),
		jwt.WithAudience(intakeAudience), jwt.WithExpirationRequired(), jwt.WithIssuedAt(),
		jwt.WithTimeFunc(func() time.Time { return now }))
	if err != nil || claims.IssuedAt == nil || claims.ExpiresAt.Sub(claims.IssuedAt.Time) > intakeTokenLifetime {
		return valuer.UUID{}, denied
	}
	id, err := valuer.NewUUID(claims.Subject)
	if err != nil || id.IsZero() {
		return valuer.UUID{}, denied
	}
	return id, nil
}

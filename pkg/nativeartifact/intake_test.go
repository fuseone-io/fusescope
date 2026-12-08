package nativeartifact

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fuseone-io/fusescope/pkg/errors"
	"github.com/fuseone-io/fusescope/pkg/ingestionkeys"
	"github.com/fuseone-io/fusescope/pkg/valuer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIntakeCredential(t *testing.T) {
	file := filepath.Join(t.TempDir(), "key")
	require.NoError(t, os.WriteFile(file, []byte("unusable"), 0o600))
	_, err := LoadIntakeAuthority(file)
	require.Error(t, err)

	authority := testAuthority(27)
	id := valuer.GenerateUUID()
	now := time.Now().UTC().Truncate(time.Second)
	credential, err := authority.Issue(id.StringValue(), now)
	require.NoError(t, err)
	got, err := authority.verify("Bearer "+credential.Token, now)
	require.NoError(t, err)
	assert.Equal(t, id, got)
	_, err = authority.verify("Bearer "+credential.Token, credential.ExpiresAt)
	require.Error(t, err)
	_, err = testAuthority(35).verify("Bearer "+credential.Token, now)
	require.Error(t, err)
	_, err = authority.Issue("missing-instance-uid", now)
	require.Error(t, err)
}

func TestNativeArtifactIntake(t *testing.T) {
	orgID, keyID, collectorID := valuer.GenerateUUID(), valuer.GenerateUUID(), valuer.GenerateUUID()
	authority := testAuthority(36)
	credential, err := authority.Issue(collectorID.StringValue(), time.Now())
	require.NoError(t, err)

	keys := &intakeTestKeys{key: &ingestionkeys.Key{ID: keyID, OrgID: orgID}}
	archive := &intakeTestArchive{}
	logger := slog.New(slog.DiscardHandler)
	handler := NewIntakeHandler(logger, authority, keys, archive, IntakeConfig{CgroupRoot: "/delegate", QuotaBytes: 128})

	request := func(scheme string, body io.Reader) *http.Request {
		r := httptest.NewRequest(http.MethodPost, scheme+"://backend"+IntakePath, body)
		r.Header.Set("Authorization", "Bearer "+credential.Token)
		r.Header.Set("Content-Type", "application/octet-stream")
		r.Header.Set("FuseScope-Artifact-Key", "authorized")
		r.Header.Set("FuseScope-Artifact-Organization", orgID.StringValue())
		r.Header.Set("FuseScope-Artifact-Kind", "debuginfo")
		r.Header.Set("FuseScope-Artifact-Identity", "cafe")
		r.Header.Set("FuseScope-Artifact-Architecture", "arm64")
		r.Header.Set("FuseScope-Artifact-Release", "v1")
		return r
	}

	for _, tt := range []struct {
		name   string
		change func(*http.Request)
		status int
	}{
		{name: "plaintext", change: func(r *http.Request) { r.TLS = nil }, status: http.StatusUnauthorized},
		{name: "application key alone", change: func(r *http.Request) { r.Header.Del("Authorization") }, status: http.StatusUnauthorized},
		{name: "public key", change: func(r *http.Request) { r.Header.Set("FuseScope-Artifact-Key", "rum_pub_abc") }, status: http.StatusForbidden},
		{name: "wrong organization", change: func(r *http.Request) {
			r.Header.Set("FuseScope-Artifact-Organization", valuer.GenerateUUID().StringValue())
		}, status: http.StatusForbidden},
		{name: "wrong build ID format", change: func(r *http.Request) { r.Header.Set("FuseScope-Artifact-Identity", "invalid") }, status: http.StatusBadRequest},
		{name: "multiple org headers", change: func(r *http.Request) { r.Header.Add("FuseScope-Artifact-Organization", orgID.StringValue()) }, status: http.StatusBadRequest},
		{name: "oversized length", change: func(r *http.Request) { r.ContentLength = maxBinaryBytes + 1 }, status: http.StatusRequestEntityTooLarge},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := request("https", unreadableIntakeBody{t})
			tt.change(r)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, r)
			assert.Equal(t, tt.status, response.Code)
			assert.Zero(t, archive.calls)
		})
	}

	t.Run("oversized streaming body", func(t *testing.T) {
		r := request("https", io.LimitReader(zeroIntakeReader{}, maxBinaryBytes+1))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, r)
		assert.Equal(t, http.StatusRequestEntityTooLarge, response.Code)
		assert.Zero(t, archive.calls)
	})

	r := request("https", strings.NewReader("native binary"))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, r)
	require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
	assert.Equal(t, 1, archive.calls)
	assert.Equal(t, orgID, archive.org)
	assert.Equal(t, "key:"+keyID.StringValue(), archive.origin.Uploader)
	assert.Equal(t, "v1", archive.origin.Release)
	assert.Equal(t, BinaryKey{Kind: KindDebugInfo, Identity: "cafe", Architecture: "arm64"}, archive.key)
	assert.Equal(t, "native binary", archive.body)
	assert.EqualValues(t, 128, archive.quota)
	assert.Equal(t, "/delegate", archive.cgroup)
	var receipt map[string]string
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &receipt))
	assert.NotEmpty(t, receipt["id"])

	archive.err = errors.NewInvalidInputf(errInvalidSymbols, "invalid ELF")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request("https", strings.NewReader("mismatch")))
	assert.Equal(t, http.StatusUnprocessableEntity, response.Code)
}

func testAuthority(fill byte) *IntakeAuthority {
	key := make([]byte, 32)
	for i := range key {
		key[i] = fill
	}
	return &IntakeAuthority{key: key}
}

type unreadableIntakeBody struct{ t *testing.T }

func (body unreadableIntakeBody) Read([]byte) (int, error) {
	body.t.Helper()
	body.t.Error("request body was read before authorization or validation")
	return 0, io.EOF
}

type zeroIntakeReader struct{}

func (zeroIntakeReader) Read(buffer []byte) (int, error) { return len(buffer), nil }

type intakeTestKeys struct{ key *ingestionkeys.Key }

func (keys *intakeTestKeys) Authenticate(_ context.Context, secret, signal string) (*ingestionkeys.Key, error) {
	if secret != "authorized" || signal != "artifacts" {
		return nil, errors.NewUnauthenticatedf(errors.CodeUnauthenticated, "denied")
	}
	return keys.key, nil
}

type intakeTestArchive struct {
	calls  int
	org    valuer.UUID
	origin UploadContext
	key    BinaryKey
	body   string
	quota  int64
	cgroup string
	err    error
}

func (archive *intakeTestArchive) AdmitBinary(_ context.Context, cgroup string, org valuer.UUID, quota int64, key BinaryKey, body []byte, origin UploadContext) (*Candidate, error) {
	archive.calls++
	archive.cgroup, archive.org, archive.quota = cgroup, org, quota
	archive.key, archive.body, archive.origin = key, string(body), origin
	return &Candidate{ID: valuer.GenerateUUID(), Digest: "digest"}, archive.err
}

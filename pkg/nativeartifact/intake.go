package nativeartifact

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/fuseone-io/fusescope/pkg/errors"
	"github.com/fuseone-io/fusescope/pkg/ingestionkeys"
	"github.com/fuseone-io/fusescope/pkg/valuer"
)

const (
	// IntakePath is registered only on the TLS listener for ingress collectors.
	IntakePath      = "/internal/v1/artifacts/native"
	intakeReadLimit = 30 * time.Second
	intakeDeadline  = 50 * time.Second
	intakeHeader    = "FuseScope-Artifact-"
)

type IntakeConfig struct {
	SigningKeyFile string `mapstructure:"signing_key_file"`
	CgroupRoot     string `mapstructure:"cgroup_root"`
	QuotaBytes     int64  `mapstructure:"quota_bytes"`
}

func (config IntakeConfig) Enabled() bool { return config.SigningKeyFile != "" }

func (config IntakeConfig) validate() error {
	if !config.Enabled() && config.CgroupRoot == "" && config.QuotaBytes == 0 {
		return nil
	}
	if !config.Enabled() || config.CgroupRoot == "" || config.QuotaBytes <= 0 {
		return errors.NewInvalidInputf(errors.CodeInvalidInput, "nativeartifacts.intake needs signing_key_file, cgroup_root and a positive quota_bytes")
	}
	return nil
}

type intakeKeys interface {
	Authenticate(ctx context.Context, secret, signal string) (*ingestionkeys.Key, error)
}

type intakeArchive interface {
	AdmitBinary(ctx context.Context, cgroupRoot string, orgID valuer.UUID, quotaBytes int64, key BinaryKey, binary []byte, origin UploadContext) (*Candidate, error)
}

type intakeHandler struct {
	logger    *slog.Logger
	authority *IntakeAuthority
	keys      intakeKeys
	archive   intakeArchive
	config    IntakeConfig
	upload    chan struct{}
}

func NewIntakeHandler(logger *slog.Logger, authority *IntakeAuthority, keys intakeKeys, archive intakeArchive, config IntakeConfig) http.Handler {
	return &intakeHandler{logger: logger, authority: authority, keys: keys, archive: archive, config: config, upload: make(chan struct{}, 1)}
}

func (handler *intakeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	now := time.Now()
	if r.TLS == nil || len(r.Header.Values("Authorization")) != 1 {
		http.Error(w, "collector credential required", http.StatusUnauthorized)
		return
	}
	if _, err := handler.authority.verify(r.Header.Get("Authorization"), now); err != nil {
		http.Error(w, "collector credential not authorized", http.StatusUnauthorized)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), intakeDeadline)
	defer cancel()
	r = r.WithContext(ctx)
	metadata, valid := parseIntakeMetadata(r)
	if !valid {
		http.Error(w, "invalid native artifact metadata", http.StatusBadRequest)
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/octet-stream" || r.Header.Get("Content-Encoding") != "" {
		http.Error(w, "native artifact body must be application/octet-stream", http.StatusUnsupportedMediaType)
		return
	}
	if r.ContentLength > maxBinaryBytes {
		http.Error(w, "native artifact exceeds upload limit", http.StatusRequestEntityTooLarge)
		return
	}

	select {
	case handler.upload <- struct{}{}:
		defer func() { <-handler.upload }()
	default:
		w.Header().Set("Retry-After", "1")
		http.Error(w, "native artifact intake busy", http.StatusServiceUnavailable)
		return
	}

	key, err := handler.keys.Authenticate(ctx, r.Header.Get(intakeHeader+"Key"), "artifacts")
	if err != nil {
		if errors.Ast(err, errors.TypeUnauthenticated) {
			http.Error(w, "artifact key not authorized", http.StatusForbidden)
		} else {
			handler.unavailable(w, ctx, err)
		}
		return
	}
	if key.OrgID != metadata.org {
		http.Error(w, "artifact key belongs to another organization", http.StatusForbidden)
		return
	}
	metadata.origin.Uploader = "key:" + key.ID.StringValue()
	handler.receive(w, r, metadata)
}

type intakeMetadata struct {
	org    valuer.UUID
	key    BinaryKey
	origin UploadContext
}

func parseIntakeMetadata(r *http.Request) (intakeMetadata, bool) {
	for _, name := range []string{"Key", "Organization", "Kind", "Identity", "Architecture", "Application", "Release", "Service"} {
		if len(r.Header.Values(intakeHeader+name)) > 1 {
			return intakeMetadata{}, false
		}
	}
	organization, err := valuer.NewUUID(r.Header.Get(intakeHeader + "Organization"))
	if err != nil || organization.IsZero() {
		return intakeMetadata{}, false
	}
	binary := BinaryKey{
		Kind:         r.Header.Get(intakeHeader + "Kind"),
		Identity:     r.Header.Get(intakeHeader + "Identity"),
		Architecture: r.Header.Get(intakeHeader + "Architecture"),
	}
	if !validKey(binary) {
		return intakeMetadata{}, false
	}
	var app valuer.UUID
	if value := r.Header.Get(intakeHeader + "Application"); value != "" {
		app, err = valuer.NewUUID(value)
		if err != nil || app.IsZero() {
			return intakeMetadata{}, false
		}
	}
	release, service := r.Header.Get(intakeHeader+"Release"), r.Header.Get(intakeHeader+"Service")
	if len(release) > maxUploadContextFieldBytes || len(service) > maxUploadContextFieldBytes ||
		strings.ContainsAny(release, "\r\n\x00") || strings.ContainsAny(service, "\r\n\x00") {
		return intakeMetadata{}, false
	}
	return intakeMetadata{org: organization, key: binary, origin: UploadContext{ApplicationID: app, Release: release, Service: service}}, true
}

func (handler *intakeHandler) receive(w http.ResponseWriter, r *http.Request, metadata intakeMetadata) {
	ctx := r.Context()
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(time.Now().Add(intakeReadLimit)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		handler.unavailable(w, ctx, err)
		return
	}
	defer func() { _ = controller.SetReadDeadline(time.Time{}) }()

	body := http.MaxBytesReader(w, r.Body, maxBinaryBytes)
	content, err := io.ReadAll(body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		switch {
		case errors.As(err, &tooLarge):
			http.Error(w, "native artifact exceeds upload limit", http.StatusRequestEntityTooLarge)
		case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, os.ErrDeadlineExceeded):
			http.Error(w, "native artifact upload timed out", http.StatusRequestTimeout)
		default:
			http.Error(w, "native artifact upload incomplete", http.StatusBadRequest)
		}
		return
	}
	if len(content) == 0 {
		http.Error(w, "native artifact body is empty", http.StatusBadRequest)
		return
	}

	candidate, err := handler.archive.AdmitBinary(ctx, handler.config.CgroupRoot, metadata.org, handler.config.QuotaBytes, metadata.key, content, metadata.origin)
	if err != nil {
		switch {
		case errors.Asc(err, errQuotaExceeded):
			http.Error(w, "native artifact quota exceeded", http.StatusConflict)
		case errors.Ast(err, errors.TypeInvalidInput):
			http.Error(w, "native artifact rejected", http.StatusUnprocessableEntity)
		case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
			http.Error(w, "native artifact processing timed out", http.StatusRequestTimeout)
		default:
			handler.unavailable(w, ctx, err)
		}
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	receipt := struct {
		ID     string `json:"id"`
		Digest string `json:"digest"`
	}{ID: candidate.ID.StringValue(), Digest: candidate.Digest}
	_ = json.NewEncoder(w).Encode(receipt)
}

func (handler *intakeHandler) unavailable(w http.ResponseWriter, ctx context.Context, err error) {
	if ctx.Err() == nil {
		handler.logger.WarnContext(ctx, "native artifact intake unavailable", errors.Attr(err))
	}
	http.Error(w, "native artifact intake unavailable", http.StatusServiceUnavailable)
}

package snapshots

import (
	"cloudforge/core/internal/databases"
	"cloudforge/core/internal/persistence"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zalando/go-keyring"
)

const (
	r2SettingKey = "snapshotR2Config"
	r2VaultEntry = "cloudflare-r2-credentials"
)

type R2ConfigInput struct {
	AccountID       string `json:"accountId"`
	AccessKeyID     string `json:"accessKeyId"`
	SecretAccessKey string `json:"secretAccessKey"`
	Bucket          string `json:"bucket"`
	Endpoint        string `json:"endpoint"`
	Region          string `json:"region"`
	Prefix          string `json:"prefix"`
}

type R2State struct {
	Configured     bool       `json:"configured"`
	Verified       bool       `json:"verified"`
	HasCredentials bool       `json:"hasCredentials"`
	AccountID      string     `json:"accountId,omitempty"`
	Bucket         string     `json:"bucket,omitempty"`
	Endpoint       string     `json:"endpoint,omitempty"`
	Region         string     `json:"region,omitempty"`
	Prefix         string     `json:"prefix,omitempty"`
	LastTestedAt   *time.Time `json:"lastTestedAt,omitempty"`
	Error          string     `json:"error,omitempty"`
}

type r2SavedConfig struct {
	AccountID    string     `json:"accountId"`
	Bucket       string     `json:"bucket"`
	Endpoint     string     `json:"endpoint"`
	Region       string     `json:"region"`
	Prefix       string     `json:"prefix"`
	Verified     bool       `json:"verified"`
	LastTestedAt *time.Time `json:"lastTestedAt,omitempty"`
	Error        string     `json:"error,omitempty"`
}

type r2Credentials struct {
	AccessKeyID     string `json:"accessKeyId"`
	SecretAccessKey string `json:"secretAccessKey"`
}

type r2Store struct {
	store         *persistence.Store
	vault         tokenVault
	client        *http.Client
	installation  string
	allowInsecure bool
	retryWait     time.Duration
	mu            sync.Mutex
	state         R2State
	creds         r2Credentials
}

var (
	r2AccountIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	r2BucketPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)
	r2RegionPattern    = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)
	r2NetworkErr       = errors.New("não foi possível se comunicar com o Cloudflare R2")
)

func newR2Store(store *persistence.Store, installation string) *r2Store {
	service := "Cloudforge-" + installation
	r := &r2Store{
		store:        store,
		vault:        osVault{service, r2VaultEntry},
		client:       &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		installation: installation,
		retryWait:    retryDelay,
	}
	r.load()
	return r
}

func (r *r2Store) load() {
	var saved r2SavedConfig
	if r.store.Setting(r2SettingKey, &saved) != nil || saved.AccountID == "" || saved.Bucket == "" || saved.Endpoint == "" {
		return
	}
	if saved.Region == "" {
		saved.Region = "auto"
	}
	var creds r2Credentials
	hasCreds := false
	if raw, err := r.vault.Get(); err == nil && json.Unmarshal([]byte(raw), &creds) == nil &&
		creds.AccessKeyID != "" && creds.SecretAccessKey != "" {
		hasCreds = true
	}
	errText := saved.Error
	if !hasCreds && errText == "" {
		errText = "credenciais do Cloudflare R2 ausentes no cofre do sistema"
	}
	r.creds = creds
	r.state = R2State{
		Configured:     true,
		Verified:       saved.Verified && hasCreds,
		HasCredentials: hasCreds,
		AccountID:      saved.AccountID,
		Bucket:         saved.Bucket,
		Endpoint:       saved.Endpoint,
		Region:         saved.Region,
		Prefix:         saved.Prefix,
		LastTestedAt:   saved.LastTestedAt,
		Error:          errText,
	}
}

func (r *r2Store) status() R2State {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state
}

func (r *r2Store) ID() string          { return ProviderCloudflareR2 }
func (r *r2Store) DisplayName() string { return "Cloudflare R2" }

func (r *r2Store) ConfiguredScope() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.state.Configured {
		return ""
	}
	return r2ScopeID(r.state.AccountID, r.state.Bucket, r.state.Prefix)
}

func (r *r2Store) Ready() (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.state.Configured {
		return "", errors.New("configure o Cloudflare R2 em Configurações → Cloudflare R2")
	}
	if !r.state.HasCredentials || r.creds.AccessKeyID == "" || r.creds.SecretAccessKey == "" {
		return "", errors.New("credenciais do Cloudflare R2 ausentes no cofre do sistema")
	}
	if !r.state.Verified {
		return "", errors.New("teste e salve a conexão do Cloudflare R2 antes de utilizá-lo")
	}
	return r2ScopeID(r.state.AccountID, r.state.Bucket, r.state.Prefix), nil
}

func r2ScopeID(accountID, bucket, prefix string) string {
	scope := "r2:" + accountID + "/" + bucket
	if prefix != "" {
		scope += "/" + prefix
	}
	return scope
}

func containsControlOrWhitespace(s string) bool {
	for _, ch := range s {
		if ch <= 0x20 || ch == 0x7f {
			return true
		}
	}
	return false
}

func validateR2Endpoint(raw, accountID string, allowInsecure bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = fmt.Sprintf("https://%s.r2.cloudflarestorage.com", accountID)
	}
	raw = strings.TrimRight(raw, "/")
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("informe um endpoint válido do Cloudflare R2 (ex.: https://<account-id>.r2.cloudflarestorage.com)")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" {
		host := u.Hostname()
		ip := net.ParseIP(host)
		if !allowInsecure || scheme != "http" || (host != "localhost" && (ip == nil || !ip.IsLoopback())) {
			return "", errors.New("o endpoint do Cloudflare R2 deve usar HTTPS")
		}
	}
	return scheme + "://" + u.Host, nil
}

func validateR2Prefix(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	p = strings.Trim(p, "/")
	if p == "" {
		return "", nil
	}
	if len(p) > 256 || strings.Contains(p, "\\") || strings.Contains(p, "//") {
		return "", errors.New("o prefixo do bucket é inválido")
	}
	for _, ch := range p {
		if ch < 0x20 || ch == 0x7f {
			return "", errors.New("o prefixo do bucket contém caracteres inválidos")
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", errors.New("o prefixo do bucket é inválido")
		}
	}
	return p, nil
}

func (r *r2Store) normalizeInput(input R2ConfigInput, fallbackSaved bool) (r2SavedConfig, r2Credentials, bool, error) {
	r.mu.Lock()
	existingState := r.state
	existingCreds := r.creds
	r.mu.Unlock()

	if fallbackSaved && existingState.Configured &&
		strings.TrimSpace(input.AccountID) == "" &&
		strings.TrimSpace(input.Bucket) == "" &&
		strings.TrimSpace(input.Endpoint) == "" &&
		strings.TrimSpace(input.AccessKeyID) == "" &&
		strings.TrimSpace(input.SecretAccessKey) == "" {
		if !existingState.HasCredentials {
			return r2SavedConfig{}, r2Credentials{}, true, errors.New("credenciais do Cloudflare R2 ausentes no cofre do sistema")
		}
		return r2SavedConfig{
			AccountID: existingState.AccountID,
			Bucket:    existingState.Bucket,
			Endpoint:  existingState.Endpoint,
			Region:    existingState.Region,
			Prefix:    existingState.Prefix,
		}, existingCreds, true, nil
	}

	accountID := strings.TrimSpace(input.AccountID)
	if !r2AccountIDPattern.MatchString(accountID) {
		return r2SavedConfig{}, r2Credentials{}, false, errors.New("informe um Account ID válido do Cloudflare R2")
	}
	bucket := strings.TrimSpace(input.Bucket)
	if !r2BucketPattern.MatchString(bucket) {
		return r2SavedConfig{}, r2Credentials{}, false, errors.New("informe um nome de bucket válido (3 a 63 caracteres minúsculos, números ou hífens)")
	}
	endpoint, err := validateR2Endpoint(input.Endpoint, accountID, r.allowInsecure)
	if err != nil {
		return r2SavedConfig{}, r2Credentials{}, false, err
	}
	region := strings.TrimSpace(input.Region)
	if region == "" {
		region = "auto"
	}
	if !r2RegionPattern.MatchString(region) {
		return r2SavedConfig{}, r2Credentials{}, false, errors.New("informe uma região válida para o Cloudflare R2 (padrão: auto)")
	}
	prefix, err := validateR2Prefix(input.Prefix)
	if err != nil {
		return r2SavedConfig{}, r2Credentials{}, false, err
	}
	accessKey := strings.TrimSpace(input.AccessKeyID)
	secretKey := strings.TrimSpace(input.SecretAccessKey)
	if accessKey == "" && existingState.HasCredentials {
		accessKey = existingCreds.AccessKeyID
	}
	if secretKey == "" && existingState.HasCredentials {
		secretKey = existingCreds.SecretAccessKey
	}
	if accessKey == "" || len(accessKey) > 256 || containsControlOrWhitespace(accessKey) {
		return r2SavedConfig{}, r2Credentials{}, false, errors.New("informe um Access Key ID válido do Cloudflare R2")
	}
	if secretKey == "" || len(secretKey) > 512 || containsControlOrWhitespace(secretKey) {
		return r2SavedConfig{}, r2Credentials{}, false, errors.New("informe uma Secret Access Key válida do Cloudflare R2")
	}
	matchesSaved := existingState.Configured &&
		existingState.AccountID == accountID &&
		existingState.Bucket == bucket &&
		existingState.Endpoint == endpoint &&
		existingState.Region == region &&
		existingState.Prefix == prefix
	return r2SavedConfig{
		AccountID: accountID,
		Bucket:    bucket,
		Endpoint:  endpoint,
		Region:    region,
		Prefix:    prefix,
	}, r2Credentials{AccessKeyID: accessKey, SecretAccessKey: secretKey}, matchesSaved, nil
}

func (r *r2Store) Test(ctx context.Context, input R2ConfigInput) (R2State, error) {
	cfg, creds, matchesSaved, err := r.normalizeInput(input, true)
	if err != nil {
		return r.status(), err
	}
	testErr := r.testConnection(ctx, cfg, creds)
	now := time.Now().UTC()
	if matchesSaved {
		r.mu.Lock()
		if r.state.Configured && r.state.AccountID == cfg.AccountID && r.state.Bucket == cfg.Bucket &&
			r.state.Endpoint == cfg.Endpoint && r.state.Region == cfg.Region && r.state.Prefix == cfg.Prefix {
			r.state.LastTestedAt = &now
			if testErr != nil {
				r.state.Verified = false
				r.state.Error = testErr.Error()
			} else {
				r.state.Verified = true
				r.state.Error = ""
			}
			_ = r.store.Set(r2SettingKey, r2SavedConfig{
				AccountID:    r.state.AccountID,
				Bucket:       r.state.Bucket,
				Endpoint:     r.state.Endpoint,
				Region:       r.state.Region,
				Prefix:       r.state.Prefix,
				Verified:     r.state.Verified,
				LastTestedAt: r.state.LastTestedAt,
				Error:        r.state.Error,
			})
		}
		state := r.state
		r.mu.Unlock()
		return state, testErr
	}
	return r.status(), testErr
}

func (r *r2Store) Configure(ctx context.Context, input R2ConfigInput) (R2State, error) {
	cfg, creds, _, err := r.normalizeInput(input, false)
	if err != nil {
		return R2State{}, err
	}
	if err := r.testConnection(ctx, cfg, creds); err != nil {
		return R2State{}, err
	}
	rawCreds, err := json.Marshal(creds)
	if err != nil {
		return R2State{}, err
	}
	if err := r.vault.Set(string(rawCreds)); err != nil {
		return R2State{}, errors.New("o cofre do sistema está indisponível para salvar as credenciais do Cloudflare R2")
	}
	now := time.Now().UTC()
	cfg.Verified = true
	cfg.LastTestedAt = &now
	cfg.Error = ""
	if err := r.store.Set(r2SettingKey, cfg); err != nil {
		return R2State{}, errors.New("não foi possível salvar a configuração do Cloudflare R2")
	}
	r.mu.Lock()
	r.creds = creds
	r.state = R2State{
		Configured:     true,
		Verified:       true,
		HasCredentials: true,
		AccountID:      cfg.AccountID,
		Bucket:         cfg.Bucket,
		Endpoint:       cfg.Endpoint,
		Region:         cfg.Region,
		Prefix:         cfg.Prefix,
		LastTestedAt:   &now,
	}
	state := r.state
	r.mu.Unlock()
	return state, nil
}

func (r *r2Store) Remove() error {
	if err := r.vault.Delete(); err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return errors.New("o cofre do sistema recusou a remoção das credenciais do Cloudflare R2")
	}
	if err := r.store.Set(r2SettingKey, r2SavedConfig{}); err != nil {
		return errors.New("não foi possível limpar a configuração do Cloudflare R2")
	}
	r.mu.Lock()
	r.creds = r2Credentials{}
	r.state = R2State{}
	r.mu.Unlock()
	return nil
}

func (r *r2Store) testConnection(ctx context.Context, cfg r2SavedConfig, creds r2Credentials) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	// 1. Verify endpoint, credentials, and bucket existence.
	resp, err := r.doSigned(ctx, cfg, creds, http.MethodHead, "", nil, nil, nil)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return r2HTTPError(resp.StatusCode, nil)
	}

	// 2. Verify ListBucket permission.
	query := url.Values{"list-type": {"2"}, "max-keys": {"1"}}
	if cfg.Prefix != "" {
		query.Set("prefix", cfg.Prefix+"/")
	}
	resp, err = r.doSigned(ctx, cfg, creds, http.MethodGet, "", query, nil, nil)
	if err != nil {
		return err
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	_ = resp.Body.Close()
	if readErr != nil {
		return r2NetworkErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return r2HTTPError(resp.StatusCode, body)
	}

	// 3. Verify PutObject, HeadObject, and DeleteObject permissions via an ephemeral probe object.
	probeToken, err := opaqueID()
	if err != nil {
		return err
	}
	probeKey := joinR2Key(cfg.Prefix, ".cloudforge-connection-test-"+probeToken)
	probeData := []byte("cloudforge-r2-probe")
	md := md5.Sum(probeData)
	putResp, err := r.doSigned(ctx, cfg, creds, http.MethodPut, probeKey, nil, probeData, map[string]string{
		"Content-Type": "application/octet-stream",
		"Content-MD5":  base64.StdEncoding.EncodeToString(md[:]),
	})
	if err != nil {
		return err
	}
	putBody, _ := io.ReadAll(io.LimitReader(putResp.Body, 64*1024))
	_ = putResp.Body.Close()
	if putResp.StatusCode < 200 || putResp.StatusCode >= 300 {
		return r2HTTPError(putResp.StatusCode, putBody)
	}

	cleaned := false
	defer func() {
		if !cleaned {
			cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cleanCancel()
			if delResp, delErr := r.doSigned(cleanCtx, cfg, creds, http.MethodDelete, probeKey, nil, nil, nil); delErr == nil {
				_ = delResp.Body.Close()
			}
		}
	}()

	headResp, err := r.doSigned(ctx, cfg, creds, http.MethodHead, probeKey, nil, nil, nil)
	if err != nil {
		return err
	}
	_ = headResp.Body.Close()
	if headResp.StatusCode < 200 || headResp.StatusCode >= 300 {
		return r2HTTPError(headResp.StatusCode, nil)
	}

	delResp, err := r.doSigned(ctx, cfg, creds, http.MethodDelete, probeKey, nil, nil, nil)
	if err != nil {
		return err
	}
	delBody, _ := io.ReadAll(io.LimitReader(delResp.Body, 64*1024))
	_ = delResp.Body.Close()
	if delResp.StatusCode < 200 || delResp.StatusCode >= 300 {
		return r2HTTPError(delResp.StatusCode, delBody)
	}
	cleaned = true
	return nil
}

func (r *r2Store) activeConfig() (r2SavedConfig, r2Credentials, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.state.Configured || !r.state.Verified || !r.state.HasCredentials ||
		r.creds.AccessKeyID == "" || r.creds.SecretAccessKey == "" {
		return r2SavedConfig{}, r2Credentials{}, errors.New("configure e valide o Cloudflare R2 antes de utilizá-lo")
	}
	return r2SavedConfig{
		AccountID: r.state.AccountID,
		Bucket:    r.state.Bucket,
		Endpoint:  r.state.Endpoint,
		Region:    r.state.Region,
		Prefix:    r.state.Prefix,
		Verified:  r.state.Verified,
	}, r.creds, nil
}

func (r *r2Store) requireScope(scopeID string) (r2SavedConfig, r2Credentials, error) {
	cfg, creds, err := r.activeConfig()
	if err != nil {
		return r2SavedConfig{}, r2Credentials{}, err
	}
	if scopeID != "" && r2ScopeID(cfg.AccountID, cfg.Bucket, cfg.Prefix) != scopeID {
		return r2SavedConfig{}, r2Credentials{}, errors.New("a configuração ativa do Cloudflare R2 foi alterada")
	}
	return cfg, creds, nil
}

func joinR2Key(parts ...string) string {
	var nonEmpty []string
	for _, part := range parts {
		trimmed := strings.Trim(part, "/")
		if trimmed != "" {
			nonEmpty = append(nonEmpty, trimmed)
		}
	}
	return strings.Join(nonEmpty, "/")
}

func awsURIEncode(s string, encodeSlash bool) string {
	var b strings.Builder
	b.Grow(len(s))
	const hexDigits = "0123456789ABCDEF"
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else if c == '/' && !encodeSlash {
			b.WriteByte('/')
		} else {
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0F])
		}
	}
	return b.String()
}

func canonicalQueryString(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var pairs []string
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		ek := awsURIEncode(k, true)
		for _, v := range vals {
			pairs = append(pairs, ek+"="+awsURIEncode(v, true))
		}
	}
	return strings.Join(pairs, "&")
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

func (r *r2Store) doSigned(ctx context.Context, cfg r2SavedConfig, creds r2Credentials, method, key string, query url.Values, body []byte, headers map[string]string) (*http.Response, error) {
	parsed, err := url.Parse(cfg.Endpoint)
	if err != nil {
		return nil, errors.New("endpoint do Cloudflare R2 inválido")
	}
	rawPathUnescaped := "/" + cfg.Bucket
	canonicalURI := "/" + awsURIEncode(cfg.Bucket, true)
	if key != "" {
		trimmed := strings.TrimLeft(key, "/")
		rawPathUnescaped += "/" + trimmed
		canonicalURI += "/" + awsURIEncode(trimmed, false)
	}
	canonQuery := canonicalQueryString(query)
	reqURL := &url.URL{
		Scheme:   parsed.Scheme,
		Host:     parsed.Host,
		Path:     rawPathUnescaped,
		RawPath:  canonicalURI,
		RawQuery: canonQuery,
	}
	var bodyReader io.Reader
	if body != nil {
		bodyReader = newPacedBodyReader(ctx, body, reqURL.String())
	}
	req, err := http.NewRequestWithContext(ctx, method, reqURL.String(), bodyReader)
	if err != nil {
		return nil, r2NetworkErr
	}
	// Preserve exact signed path encoding so spaces in folder names match the SigV4 canonical URI.
	req.URL.RawPath = canonicalURI
	req.URL.RawQuery = canonQuery
	if body != nil {
		req.ContentLength = int64(len(body))
	}

	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	sum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(sum[:])

	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	headerMap := map[string]string{
		"host": parsed.Host,
	}
	for k, vals := range req.Header {
		lk := strings.ToLower(k)
		clean := make([]string, 0, len(vals))
		for _, v := range vals {
			clean = append(clean, strings.Join(strings.Fields(strings.TrimSpace(v)), " "))
		}
		headerMap[lk] = strings.Join(clean, ",")
	}
	headerNames := make([]string, 0, len(headerMap))
	for k := range headerMap {
		headerNames = append(headerNames, k)
	}
	sort.Strings(headerNames)
	var canonicalHeaders strings.Builder
	for _, k := range headerNames {
		canonicalHeaders.WriteString(k)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(headerMap[k])
		canonicalHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(headerNames, ";")
	canonicalReq := strings.Join([]string{
		method,
		canonicalURI,
		canonQuery,
		canonicalHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")
	reqHash := sha256.Sum256([]byte(canonicalReq))
	scope := dateStamp + "/" + cfg.Region + "/s3/aws4_request"
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(reqHash[:]),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+creds.SecretAccessKey), dateStamp)
	kRegion := hmacSHA256(kDate, cfg.Region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))
	authHeader := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		creds.AccessKeyID, scope, signedHeaders, signature)
	req.Header.Set("Authorization", authHeader)

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, r2NetworkErr
	}
	return resp, nil
}

type s3ErrorXML struct {
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

func r2HTTPError(status int, body []byte) error {
	var parsed s3ErrorXML
	if len(body) > 0 {
		_ = xml.Unmarshal(body, &parsed)
	}
	switch parsed.Code {
	case "InvalidAccessKeyId", "SignatureDoesNotMatch", "AuthorizationHeaderMalformed":
		return errors.New("credenciais do Cloudflare R2 inválidas")
	case "AccessDenied":
		return errors.New("o Cloudflare R2 recusou a operação; verifique as permissões do token no bucket")
	case "NoSuchBucket":
		return errors.New("o bucket configurado no Cloudflare R2 não foi encontrado")
	case "NoSuchKey":
		return errors.New("snapshot não encontrado no Cloudflare R2")
	case "EntityTooLarge":
		return errors.New("o arquivo excede o tamanho máximo aceito pelo Cloudflare R2")
	case "SlowDown", "ServiceUnavailable", "InternalError":
		return errors.New("o Cloudflare R2 está temporariamente indisponível")
	}
	switch status {
	case 401:
		return errors.New("credenciais do Cloudflare R2 inválidas")
	case 403:
		return errors.New("o Cloudflare R2 recusou o acesso ou as permissões são insuficientes")
	case 404:
		return errors.New("bucket ou snapshot não encontrado no Cloudflare R2")
	case 429:
		return errors.New("o Cloudflare R2 atingiu o limite de requisições")
	default:
		return fmt.Errorf("o Cloudflare R2 respondeu com HTTP %d", status)
	}
}

func r2PropHeaderMap() map[string]string {
	return map[string]string{
		"cfkind":           "cfKind",
		"installation":     "installation",
		"database":         "database",
		"engine":           "engine",
		"snapshot":         "snapshot",
		"mode":             "mode",
		"format":           "format",
		"version":          "version",
		"sha256":           "sha256",
		"md5":              "md5",
		"postgresdatabase": "postgresDatabase",
		"name":             "name",
		"machine":          "machine",
		"created":          "created",
	}
}

func r2HeadersFromProps(name, machine string, created time.Time, props map[string]string) map[string]string {
	h := map[string]string{
		"X-Amz-Meta-Cfkind":       props["cfKind"],
		"X-Amz-Meta-Installation": props["installation"],
		"X-Amz-Meta-Database":     props["database"],
		"X-Amz-Meta-Engine":       props["engine"],
		"X-Amz-Meta-Snapshot":     props["snapshot"],
		"X-Amz-Meta-Mode":         props["mode"],
		"X-Amz-Meta-Format":       props["format"],
		"X-Amz-Meta-Version":      props["version"],
		"X-Amz-Meta-Sha256":       props["sha256"],
		"X-Amz-Meta-Md5":          props["md5"],
		"X-Amz-Meta-Name":         name,
		"X-Amz-Meta-Created":      created.UTC().Format(time.RFC3339Nano),
	}
	if machine != "" {
		h["X-Amz-Meta-Machine"] = url.PathEscape(machine)
	}
	if props["postgresDatabase"] != "" {
		h["X-Amz-Meta-Postgresdatabase"] = props["postgresDatabase"]
	}
	return h
}

func parseR2HeadObject(key string, header http.Header) (remoteObject, bool) {
	props := map[string]string{}
	canonical := r2PropHeaderMap()
	for k, vals := range header {
		lk := strings.ToLower(k)
		if !strings.HasPrefix(lk, "x-amz-meta-") || len(vals) == 0 {
			continue
		}
		metaKey := strings.TrimPrefix(lk, "x-amz-meta-")
		mapped, ok := canonical[metaKey]
		if !ok {
			continue
		}
		val := vals[0]
		if mapped == "machine" {
			if decoded, err := url.PathUnescape(val); err == nil {
				val = decoded
			}
		}
		props[mapped] = val
	}
	size, err := strconv.ParseInt(header.Get("Content-Length"), 10, 64)
	if err != nil || size <= 0 {
		return remoteObject{}, false
	}
	var created time.Time
	if rawCreated := props["created"]; rawCreated != "" {
		created, _ = time.Parse(time.RFC3339Nano, rawCreated)
	}
	if created.IsZero() {
		if lm := header.Get("Last-Modified"); lm != "" {
			created, _ = http.ParseTime(lm)
		}
	}
	name := props["name"]
	if name == "" {
		name = path.Base(key)
	}
	folderID := ""
	if idx := strings.LastIndex(key, "/"); idx > 0 {
		folderID = key[:idx]
	}
	return remoteObject{
		Provider: ProviderCloudflareR2,
		ID:       key,
		Name:     name,
		FolderID: folderID,
		Created:  created,
		Size:     size,
		MD5:      props["md5"],
		SHA256:   props["sha256"],
		Props:    props,
	}, true
}

func validR2Snapshot(obj remoteObject, installation, database, engine string) bool {
	p := obj.Props
	if obj.ID == "" || obj.Created.IsZero() || obj.Size <= 0 ||
		p["cfKind"] != "snapshot" || !driveID.MatchString(p["snapshot"]) ||
		p["engine"] != engine || !databases.StoredSnapshotFormat(engine, p["format"]) ||
		p["version"] == "" || (p["mode"] != "manual" && p["mode"] != "automatic") ||
		len(p["sha256"]) != 64 || len(p["md5"]) != 32 ||
		!snapshotName.MatchString(obj.Name) || !strings.HasSuffix(obj.Name, "."+p["format"]) {
		return false
	}
	if installation != "" && p["installation"] != installation {
		return false
	}
	if database != "" && p["database"] != database {
		return false
	}
	return p["installation"] != "" && p["database"] != ""
}

func (r *r2Store) EnsureFolder(ctx context.Context, scopeID string, db databases.Instance, _ bool) (remoteFolder, error) {
	cfg, _, err := r.requireScope(scopeID)
	if err != nil {
		return remoteFolder{}, err
	}
	machineName := "cloudforge - " + computerModel(ctx, r.store)
	dbFolderName := databases.SnapshotEngineName(db.Engine) + " - " + db.ID
	machinePrefix := joinR2Key(cfg.Prefix, machineName)
	folderKey := joinR2Key(machinePrefix, dbFolderName)
	return remoteFolder{
		ID:           folderKey,
		Name:         dbFolderName,
		ParentID:     machinePrefix,
		Installation: r.installation,
		DatabaseID:   db.ID,
		Engine:       db.Engine,
		Machine:      machineName,
	}, nil
}

func (r *r2Store) headObject(ctx context.Context, cfg r2SavedConfig, creds r2Credentials, key string) (remoteObject, bool, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := r.doSigned(reqCtx, cfg, creds, http.MethodHead, key, nil, nil, nil)
	if err != nil {
		return remoteObject{}, false, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode == 404 {
		return remoteObject{}, false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return remoteObject{}, false, r2HTTPError(resp.StatusCode, nil)
	}
	obj, ok := parseR2HeadObject(key, resp.Header)
	if !ok {
		return remoteObject{}, false, errors.New("o Cloudflare R2 retornou metadados inválidos do snapshot")
	}
	return obj, true, nil
}

func (r *r2Store) chooseObjectKey(ctx context.Context, cfg r2SavedConfig, creds r2Credentials, folder remoteFolder, name, snapshotID string) (string, error) {
	candidate := joinR2Key(folder.ID, name)
	existing, found, err := r.headObject(ctx, cfg, creds, candidate)
	if err != nil {
		return "", err
	}
	if !found || existing.Props["snapshot"] == snapshotID {
		return candidate, nil
	}
	suffix := snapshotID
	if len(suffix) > 8 {
		suffix = suffix[:8]
	}
	ext := strings.TrimPrefix(name, strings.SplitN(name, ".", 2)[0])
	base := strings.TrimSuffix(name, ext)
	return joinR2Key(folder.ID, base+"_"+suffix+ext), nil
}

func (r *r2Store) Upload(ctx context.Context, scopeID string, folder remoteFolder, name string, file *os.File, sum digest, props map[string]string, progress func(int)) (remoteObject, error) {
	cfg, creds, err := r.requireScope(scopeID)
	if err != nil {
		return remoteObject{}, err
	}
	objectKey, err := r.chooseObjectKey(ctx, cfg, creds, folder, name, props["snapshot"])
	if err != nil {
		return remoteObject{}, err
	}
	created := time.Now().UTC()
	metaHeaders := r2HeadersFromProps(name, folder.Machine, created, props)

	const singlePartLimit = 8 * 1024 * 1024
	if sum.Size <= singlePartLimit {
		if err := r.putSingle(ctx, cfg, creds, objectKey, file, sum, metaHeaders, progress); err != nil {
			return remoteObject{}, err
		}
	} else {
		if err := r.putMultipart(ctx, cfg, creds, objectKey, file, sum, metaHeaders, progress); err != nil {
			return remoteObject{}, err
		}
	}

	verified, found, err := r.headObject(ctx, cfg, creds, objectKey)
	if err != nil {
		return remoteObject{}, err
	}
	if !found || verified.Size != sum.Size || verified.Props["sha256"] != sum.SHA256 ||
		verified.Props["md5"] != sum.MD5 || verified.Props["snapshot"] != props["snapshot"] ||
		!validR2Snapshot(verified, folder.Installation, folder.DatabaseID, folder.Engine) {
		return remoteObject{}, errors.New("o Cloudflare R2 não confirmou a integridade do novo snapshot")
	}
	return verified, nil
}

func cleanETag(raw string) string {
	return strings.ToLower(strings.Trim(strings.TrimSpace(raw), `"`))
}

func shouldRetryR2(status int, err error) bool {
	if err != nil {
		return errors.Is(err, r2NetworkErr)
	}
	return status == 429 || status >= 500
}

func (r *r2Store) sleepRetry(ctx context.Context, attempt int) error {
	wait := time.Duration(1<<uint(attempt)) * r.retryWait
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
		return nil
	}
}

func (r *r2Store) putSingle(ctx context.Context, cfg r2SavedConfig, creds r2Credentials, key string, file *os.File, sum digest, metaHeaders map[string]string, progress func(int)) error {
	buf := make([]byte, sum.Size)
	if _, err := io.ReadFull(io.NewSectionReader(file, 0, sum.Size), buf); err != nil {
		return errors.New("falha ao ler o arquivo do snapshot para envio")
	}
	mdRaw, err := hex.DecodeString(sum.MD5)
	if err != nil {
		return errors.New("checksum MD5 inválido")
	}
	headers := map[string]string{
		"Content-Type": "application/octet-stream",
		"Content-MD5":  base64.StdEncoding.EncodeToString(mdRaw),
	}
	for k, v := range metaHeaders {
		headers[k] = v
	}
	for attempt := 0; attempt < 5; attempt++ {
		reqCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		resp, err := r.doSigned(reqCtx, cfg, creds, http.MethodPut, key, nil, buf, headers)
		if err != nil {
			cancel()
			if attempt < 4 && shouldRetryR2(0, err) {
				if sleepErr := r.sleepRetry(ctx, attempt); sleepErr != nil {
					return sleepErr
				}
				continue
			}
			return err
		}
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		etag := cleanETag(resp.Header.Get("ETag"))
		status := resp.StatusCode
		_ = resp.Body.Close()
		cancel()
		if status >= 200 && status < 300 {
			if etag != "" && etag != sum.MD5 {
				return errors.New("o Cloudflare R2 retornou um ETag divergente no upload")
			}
			progress(100)
			return nil
		}
		if attempt < 4 && shouldRetryR2(status, nil) {
			if sleepErr := r.sleepRetry(ctx, attempt); sleepErr != nil {
				return sleepErr
			}
			continue
		}
		return r2HTTPError(status, respBody)
	}
	return errors.New("não foi possível concluir o envio para o Cloudflare R2")
}

type initiateMultipartResult struct {
	UploadID string `xml:"UploadId"`
}

type completeMultipartRequest struct {
	XMLName xml.Name       `xml:"CompleteMultipartUpload"`
	Parts   []completedTag `xml:"Part"`
}

type completedTag struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

type completeMultipartResult struct {
	ETag string `xml:"ETag"`
}

func (r *r2Store) putMultipart(ctx context.Context, cfg r2SavedConfig, creds r2Credentials, key string, file *os.File, sum digest, metaHeaders map[string]string, progress func(int)) error {
	initHeaders := map[string]string{"Content-Type": "application/octet-stream"}
	for k, v := range metaHeaders {
		initHeaders[k] = v
	}
	initCtx, initCancel := context.WithTimeout(ctx, 30*time.Second)
	resp, err := r.doSigned(initCtx, cfg, creds, http.MethodPost, key, url.Values{"uploads": {""}}, nil, initHeaders)
	initCancel()
	if err != nil {
		return err
	}
	initBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return r2HTTPError(resp.StatusCode, initBody)
	}
	var initRes initiateMultipartResult
	if xml.Unmarshal(initBody, &initRes) != nil || initRes.UploadID == "" {
		return errors.New("o Cloudflare R2 não iniciou a sessão de upload multipart")
	}

	completed := false
	defer func() {
		if !completed {
			abortCtx, abortCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer abortCancel()
			if abortResp, abortErr := r.doSigned(abortCtx, cfg, creds, http.MethodDelete, key, url.Values{"uploadId": {initRes.UploadID}}, nil, nil); abortErr == nil {
				_ = abortResp.Body.Close()
			}
		}
	}()

	partSize := int64(8 * 1024 * 1024)
	if (sum.Size+partSize-1)/partSize > 10000 {
		minSize := (sum.Size + 9999) / 10000
		const mib = int64(1024 * 1024)
		partSize = ((minSize + mib - 1) / mib) * mib
	}

	var parts []completedTag
	var partMD5Concat []byte
	var offset int64
	partNum := 1
	buf := make([]byte, partSize)

	for offset < sum.Size {
		n := min(partSize, sum.Size-offset)
		if _, err := io.ReadFull(io.NewSectionReader(file, offset, n), buf[:n]); err != nil {
			return errors.New("falha ao ler parte do snapshot para upload")
		}
		partMD5 := md5.Sum(buf[:n])
		partMD5Hex := hex.EncodeToString(partMD5[:])
		partMD5Concat = append(partMD5Concat, partMD5[:]...)

		partQuery := url.Values{
			"partNumber": {strconv.Itoa(partNum)},
			"uploadId":   {initRes.UploadID},
		}
		partHeaders := map[string]string{
			"Content-Type": "application/octet-stream",
			"Content-MD5":  base64.StdEncoding.EncodeToString(partMD5[:]),
		}

		var partETag string
		var partErr error
		for attempt := 0; attempt < 5; attempt++ {
			partCtx, partCancel := context.WithTimeout(ctx, 2*time.Minute)
			pResp, err := r.doSigned(partCtx, cfg, creds, http.MethodPut, key, partQuery, buf[:n], partHeaders)
			if err != nil {
				partCancel()
				partErr = err
				if attempt < 4 && shouldRetryR2(0, err) {
					if sleepErr := r.sleepRetry(ctx, attempt); sleepErr != nil {
						return sleepErr
					}
					continue
				}
				return err
			}
			pBody, _ := io.ReadAll(io.LimitReader(pResp.Body, 64*1024))
			etag := cleanETag(pResp.Header.Get("ETag"))
			status := pResp.StatusCode
			_ = pResp.Body.Close()
			partCancel()
			if status >= 200 && status < 300 {
				if etag != "" && etag != partMD5Hex {
					return errors.New("o Cloudflare R2 retornou um ETag divergente em uma parte do upload")
				}
				if etag == "" {
					etag = partMD5Hex
				}
				partETag = etag
				partErr = nil
				break
			}
			partErr = r2HTTPError(status, pBody)
			if attempt < 4 && shouldRetryR2(status, nil) {
				if sleepErr := r.sleepRetry(ctx, attempt); sleepErr != nil {
					return sleepErr
				}
				continue
			}
			return partErr
		}
		if partErr != nil {
			return partErr
		}
		parts = append(parts, completedTag{PartNumber: partNum, ETag: `"` + partETag + `"`})
		offset += n
		partNum++
		progress(min(99, int(float64(offset)*100/float64(sum.Size))))
	}

	completePayload, err := xml.Marshal(completeMultipartRequest{Parts: parts})
	if err != nil {
		return err
	}
	completeCtx, completeCancel := context.WithTimeout(ctx, 60*time.Second)
	defer completeCancel()
	cResp, err := r.doSigned(completeCtx, cfg, creds, http.MethodPost, key, url.Values{"uploadId": {initRes.UploadID}}, completePayload, map[string]string{
		"Content-Type": "application/xml",
	})
	if err != nil {
		return err
	}
	cBody, _ := io.ReadAll(io.LimitReader(cResp.Body, 1024*1024))
	_ = cResp.Body.Close()
	if cResp.StatusCode < 200 || cResp.StatusCode >= 300 {
		return r2HTTPError(cResp.StatusCode, cBody)
	}
	var cRes completeMultipartResult
	if xml.Unmarshal(cBody, &cRes) != nil {
		return errors.New("o Cloudflare R2 retornou confirmação multipart inválida")
	}
	combined := md5.Sum(partMD5Concat)
	expectedMultipartETag := fmt.Sprintf("%s-%d", hex.EncodeToString(combined[:]), len(parts))
	if got := cleanETag(cRes.ETag); got != "" && got != expectedMultipartETag {
		return errors.New("o ETag final do upload multipart divergiu no Cloudflare R2")
	}
	completed = true
	progress(100)
	return nil
}

type listBucketResultXML struct {
	IsTruncated           bool               `xml:"IsTruncated"`
	NextContinuationToken string             `xml:"NextContinuationToken"`
	Contents              []listObjectResult `xml:"Contents"`
}

type listObjectResult struct {
	Key          string    `xml:"Key"`
	LastModified time.Time `xml:"LastModified"`
	Size         int64     `xml:"Size"`
}

func (r *r2Store) listKeys(ctx context.Context, cfg r2SavedConfig, creds r2Credentials, prefix string) ([]string, error) {
	var keys []string
	token := ""
	for {
		pageCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		q := url.Values{"list-type": {"2"}, "max-keys": {"1000"}}
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := r.doSigned(pageCtx, cfg, creds, http.MethodGet, "", q, nil, nil)
		if err != nil {
			cancel()
			return nil, err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
		status := resp.StatusCode
		_ = resp.Body.Close()
		cancel()
		if readErr != nil {
			return nil, r2NetworkErr
		}
		if status < 200 || status >= 300 {
			return nil, r2HTTPError(status, body)
		}
		var page listBucketResultXML
		if xml.Unmarshal(body, &page) != nil {
			return nil, errors.New("o Cloudflare R2 retornou uma listagem inválida")
		}
		for _, item := range page.Contents {
			if item.Key != "" {
				keys = append(keys, item.Key)
			}
		}
		if !page.IsTruncated {
			return keys, nil
		}
		if page.NextContinuationToken == "" || page.NextContinuationToken == token {
			return nil, errors.New("paginação inválida do Cloudflare R2")
		}
		token = page.NextContinuationToken
	}
}

func (r *r2Store) headMany(ctx context.Context, cfg r2SavedConfig, creds r2Credentials, keys []string) ([]remoteObject, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	results := make([]remoteObject, len(keys))
	present := make([]bool, len(keys))
	workers := min(8, len(keys))
	jobs := make(chan int, len(keys))
	for i := range keys {
		jobs <- i
	}
	close(jobs)

	var firstErr error
	var errMu sync.Mutex
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if ctx.Err() != nil {
					return
				}
				obj, found, err := r.headObject(ctx, cfg, creds, keys[idx])
				if err != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					errMu.Unlock()
					return
				}
				if found {
					results[idx] = obj
					present[idx] = true
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	out := make([]remoteObject, 0, len(keys))
	for i, ok := range present {
		if ok {
			out = append(out, results[i])
		}
	}
	return out, nil
}

func (r *r2Store) ListFolder(ctx context.Context, scopeID string, folder remoteFolder) ([]remoteObject, error) {
	cfg, creds, err := r.requireScope(scopeID)
	if err != nil {
		return nil, err
	}
	prefix := strings.TrimSuffix(folder.ID, "/") + "/"
	keys, err := r.listKeys(ctx, cfg, creds, prefix)
	if err != nil {
		return nil, err
	}
	var candidates []string
	for _, key := range keys {
		rest := strings.TrimPrefix(key, prefix)
		if rest == "" || strings.Contains(rest, "/") || !strings.HasPrefix(rest, "snapshot_") {
			continue
		}
		candidates = append(candidates, key)
	}
	objs, err := r.headMany(ctx, cfg, creds, candidates)
	if err != nil {
		return nil, err
	}
	filtered := make([]remoteObject, 0, len(objs))
	for _, obj := range objs {
		if validR2Snapshot(obj, folder.Installation, folder.DatabaseID, folder.Engine) {
			filtered = append(filtered, obj)
		}
	}
	slices.SortFunc(filtered, func(a, b remoteObject) int {
		if cmp := b.Created.Compare(a.Created); cmp != 0 {
			return cmp
		}
		return strings.Compare(b.ID, a.ID)
	})
	return filtered, nil
}

func validateR2KeyInput(key, basePrefix string) error {
	if key == "" || len(key) > 1024 || strings.HasPrefix(key, "/") || strings.Contains(key, "\\") || strings.Contains(key, "//") {
		return errors.New("identificador do snapshot no Cloudflare R2 inválido")
	}
	for _, ch := range key {
		if ch < 0x20 || ch == 0x7f {
			return errors.New("identificador do snapshot no Cloudflare R2 inválido")
		}
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return errors.New("identificador do snapshot no Cloudflare R2 inválido")
		}
	}
	if basePrefix != "" && !strings.HasPrefix(key, basePrefix+"/") {
		return errors.New("o snapshot está fora do prefixo configurado no bucket")
	}
	return nil
}

func (r *r2Store) GetObject(ctx context.Context, scopeID string, remoteID, engine string) (remoteObject, error) {
	cfg, creds, err := r.requireScope(scopeID)
	if err != nil {
		return remoteObject{}, err
	}
	if err := validateR2KeyInput(remoteID, cfg.Prefix); err != nil {
		return remoteObject{}, err
	}
	obj, found, err := r.headObject(ctx, cfg, creds, remoteID)
	if err != nil {
		return remoteObject{}, err
	}
	if !found || !validR2Snapshot(obj, "", "", engine) {
		return remoteObject{}, errors.New("snapshot indisponível ou incompatível com o banco de destino")
	}
	return obj, nil
}

func (r *r2Store) Download(ctx context.Context, scopeID string, obj remoteObject, out io.Writer, progress func(int)) error {
	cfg, creds, err := r.requireScope(scopeID)
	if err != nil {
		return err
	}
	if err := validateR2KeyInput(obj.ID, cfg.Prefix); err != nil {
		return err
	}
	resp, err := r.doSigned(ctx, cfg, creds, http.MethodGet, obj.ID, nil, nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		return r2HTTPError(resp.StatusCode, errBody)
	}
	sha, md := sha256.New(), md5.New()
	writer := io.MultiWriter(out, sha, md)
	buffer := make([]byte, 256*1024)
	var size int64
	for {
		n, err := resp.Body.Read(buffer)
		if size+int64(n) > obj.Size {
			return errors.New("o download excedeu o tamanho registrado")
		}
		if n > 0 {
			if _, writeErr := writer.Write(buffer[:n]); writeErr != nil {
				return errors.New("falha ao gravar o arquivo de destino")
			}
			size += int64(n)
			progress(int(float64(size) * 100 / float64(obj.Size)))
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return errors.New("download interrompido")
		}
	}
	if size != obj.Size || hex.EncodeToString(sha.Sum(nil)) != obj.Props["sha256"] || hex.EncodeToString(md.Sum(nil)) != obj.Props["md5"] {
		return errors.New("o arquivo baixado falhou na verificação de integridade")
	}
	return nil
}

func (r *r2Store) Delete(ctx context.Context, scopeID string, folder remoteFolder, remoteID string) error {
	cfg, creds, err := r.requireScope(scopeID)
	if err != nil {
		return err
	}
	if err := validateR2KeyInput(remoteID, cfg.Prefix); err != nil {
		return err
	}
	obj, found, err := r.headObject(ctx, cfg, creds, remoteID)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	if folder.ID != "" {
		if obj.FolderID != folder.ID || !validR2Snapshot(obj, folder.Installation, folder.DatabaseID, folder.Engine) {
			return errors.New("o snapshot não pertence à pasta de origem esperada")
		}
	}
	delCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := r.doSigned(delCtx, cfg, creds, http.MethodDelete, remoteID, nil, nil, nil)
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	_ = resp.Body.Close()
	if resp.StatusCode == 404 || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	return r2HTTPError(resp.StatusCode, body)
}

func (r *r2Store) ListRecoverable(ctx context.Context, scopeID string, currentInstallation, currentDatabaseID, engine string) ([]Snapshot, error) {
	cfg, creds, err := r.requireScope(scopeID)
	if err != nil {
		return nil, err
	}
	searchPrefix := joinR2Key(cfg.Prefix, "cloudforge - ")
	keys, err := r.listKeys(ctx, cfg, creds, searchPrefix)
	if err != nil {
		return nil, err
	}
	enginePrefix := databases.SnapshotEngineName(engine) + " - "
	var candidates []string
	for _, key := range keys {
		rel := key
		if cfg.Prefix != "" {
			rel = strings.TrimPrefix(key, cfg.Prefix+"/")
		}
		parts := strings.Split(rel, "/")
		if len(parts) != 3 {
			continue
		}
		if !strings.HasPrefix(parts[0], "cloudforge - ") ||
			!strings.HasPrefix(parts[1], enginePrefix) ||
			!strings.HasPrefix(parts[2], "snapshot_") {
			continue
		}
		candidates = append(candidates, key)
	}
	objs, err := r.headMany(ctx, cfg, creds, candidates)
	if err != nil {
		return nil, err
	}
	result := []Snapshot{}
	for _, obj := range objs {
		if !validR2Snapshot(obj, "", "", engine) {
			continue
		}
		if obj.Props["installation"] == currentInstallation && obj.Props["database"] == currentDatabaseID {
			continue
		}
		machine := obj.Props["machine"]
		if machine == "" {
			rel := obj.ID
			if cfg.Prefix != "" {
				rel = strings.TrimPrefix(obj.ID, cfg.Prefix+"/")
			}
			if idx := strings.Index(rel, "/"); idx > 0 {
				machine = rel[:idx]
			}
		}
		result = append(result, objectToSnapshot(obj, obj.FolderID, machine))
	}
	slices.SortFunc(result, func(a, b Snapshot) int { return b.Created.Compare(a.Created) })
	return result, nil
}

package snapshots

import (
	"bytes"
	"cloudforge/core/internal/databases"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type r2MockObject struct {
	Data    []byte
	Headers http.Header
	ETag    string
	ModTime time.Time
}

type r2MockMultipart struct {
	Key     string
	Headers http.Header
	Parts   map[int][]byte
}

type r2MockServer struct {
	t           *testing.T
	accessKey   string
	secretKey   string
	bucket      string
	region      string
	server      *httptest.Server
	mu          sync.Mutex
	objects     map[string]r2MockObject
	uploads     map[string]*r2MockMultipart
	uploadSeq   int
	forbidWrite bool
	forbidDel   bool
	failPart2   bool
	corruptGet  bool
}

func newR2MockServer(t *testing.T, accessKey, secretKey, bucket, region string) *r2MockServer {
	t.Helper()
	m := &r2MockServer{
		t:         t,
		accessKey: accessKey,
		secretKey: secretKey,
		bucket:    bucket,
		region:    region,
		objects:   map[string]r2MockObject{},
		uploads:   map[string]*r2MockMultipart{},
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	return m
}

func (m *r2MockServer) s3Error(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, msg)
}

func (m *r2MockServer) verifySigV4(r *http.Request, body []byte) (int, string) {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") {
		return 403, "AuthorizationHeaderMalformed"
	}
	parts := strings.Split(strings.TrimPrefix(auth, "AWS4-HMAC-SHA256 "), ",")
	kv := map[string]string{}
	for _, p := range parts {
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok {
			return 403, "AuthorizationHeaderMalformed"
		}
		kv[k] = v
	}
	credParts := strings.Split(kv["Credential"], "/")
	if len(credParts) != 5 || credParts[2] != m.region || credParts[3] != "s3" || credParts[4] != "aws4_request" {
		return 403, "AuthorizationHeaderMalformed"
	}
	if credParts[0] != m.accessKey {
		return 403, "InvalidAccessKeyId"
	}
	dateStamp := credParts[1]
	amzDate := r.Header.Get("X-Amz-Date")
	sum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(sum[:])
	if r.Header.Get("X-Amz-Content-Sha256") != payloadHash {
		return 403, "SignatureDoesNotMatch"
	}

	signedList := strings.Split(kv["SignedHeaders"], ";")
	var canonHeaders strings.Builder
	for _, hName := range signedList {
		var val string
		if hName == "host" {
			val = r.Host
		} else {
			vals := r.Header.Values(hName)
			clean := make([]string, 0, len(vals))
			for _, v := range vals {
				clean = append(clean, strings.Join(strings.Fields(strings.TrimSpace(v)), " "))
			}
			val = strings.Join(clean, ",")
		}
		canonHeaders.WriteString(hName)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(val)
		canonHeaders.WriteByte('\n')
	}

	rawURI := r.URL.RawPath
	if rawURI == "" {
		rawURI = r.URL.EscapedPath()
	}
	canonQuery := canonicalQueryString(r.URL.Query())
	canonReq := strings.Join([]string{
		r.Method,
		rawURI,
		canonQuery,
		canonHeaders.String(),
		kv["SignedHeaders"],
		payloadHash,
	}, "\n")
	reqHash := sha256.Sum256([]byte(canonReq))
	scope := strings.Join(credParts[1:], "/")
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(reqHash[:]),
	}, "\n")
	kDate := hmacSHA256([]byte("AWS4"+m.secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, m.region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	expectedSig := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))
	if kv["Signature"] != expectedSig {
		return 403, "SignatureDoesNotMatch"
	}
	return 200, ""
}

func (m *r2MockServer) handle(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		m.s3Error(w, 400, "InvalidRequest", "failed to read body")
		return
	}
	if code, errCode := m.verifySigV4(r, body); errCode != "" {
		m.s3Error(w, code, errCode, "sigv4 rejected")
		return
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, hasKey := strings.Cut(trimmed, "/")
	if bucket != m.bucket {
		m.s3Error(w, 404, "NoSuchBucket", "bucket not found")
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if !hasKey || key == "" {
		if r.Method == http.MethodHead {
			w.WriteHeader(200)
			return
		}
		if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
			prefix := r.URL.Query().Get("prefix")
			maxKeys := 1000
			if rawMax := r.URL.Query().Get("max-keys"); rawMax != "" {
				if n, err := strconv.Atoi(rawMax); err == nil && n > 0 {
					maxKeys = n
				}
			}
			cont := r.URL.Query().Get("continuation-token")
			var keys []string
			for k := range m.objects {
				if strings.HasPrefix(k, prefix) {
					keys = append(keys, k)
				}
			}
			sort.Strings(keys)
			start := 0
			if cont != "" {
				start, _ = strconv.Atoi(cont)
			}
			if start > len(keys) {
				start = len(keys)
			}
			end := min(len(keys), start+maxKeys)
			truncated := end < len(keys)
			nextToken := ""
			if truncated {
				nextToken = strconv.Itoa(end)
			}
			res := listBucketResultXML{IsTruncated: truncated, NextContinuationToken: nextToken}
			for _, k := range keys[start:end] {
				obj := m.objects[k]
				res.Contents = append(res.Contents, listObjectResult{
					Key:          k,
					LastModified: obj.ModTime,
					Size:         int64(len(obj.Data)),
				})
			}
			w.Header().Set("Content-Type", "application/xml")
			_ = xml.NewEncoder(w).Encode(res)
			return
		}
		m.s3Error(w, 405, "MethodNotAllowed", "unsupported bucket operation")
		return
	}

	q := r.URL.Query()
	if r.Method == http.MethodPost && q.Has("uploads") {
		if m.forbidWrite {
			m.s3Error(w, 403, "AccessDenied", "write forbidden")
			return
		}
		m.uploadSeq++
		id := fmt.Sprintf("upload-%d", m.uploadSeq)
		meta := http.Header{}
		for hk, hv := range r.Header {
			if strings.HasPrefix(strings.ToLower(hk), "x-amz-meta-") {
				meta[hk] = append([]string(nil), hv...)
			}
		}
		m.uploads[id] = &r2MockMultipart{Key: key, Headers: meta, Parts: map[int][]byte{}}
		w.Header().Set("Content-Type", "application/xml")
		_ = xml.NewEncoder(w).Encode(initiateMultipartResult{UploadID: id})
		return
	}

	if r.Method == http.MethodPut && q.Get("uploadId") != "" {
		if m.forbidWrite {
			m.s3Error(w, 403, "AccessDenied", "write forbidden")
			return
		}
		up := m.uploads[q.Get("uploadId")]
		if up == nil || up.Key != key {
			m.s3Error(w, 404, "NoSuchUpload", "upload not found")
			return
		}
		partNum, _ := strconv.Atoi(q.Get("partNumber"))
		if partNum == 2 && m.failPart2 {
			m.failPart2 = false
			m.s3Error(w, 503, "ServiceUnavailable", "transient error")
			return
		}
		md := md5.Sum(body)
		if r.Header.Get("Content-MD5") != base64.StdEncoding.EncodeToString(md[:]) {
			m.s3Error(w, 400, "BadDigest", "md5 mismatch")
			return
		}
		up.Parts[partNum] = append([]byte(nil), body...)
		etag := hex.EncodeToString(md[:])
		w.Header().Set("ETag", `"`+etag+`"`)
		w.WriteHeader(200)
		return
	}

	if r.Method == http.MethodPost && q.Get("uploadId") != "" {
		up := m.uploads[q.Get("uploadId")]
		if up == nil || up.Key != key {
			m.s3Error(w, 404, "NoSuchUpload", "upload not found")
			return
		}
		var req completeMultipartRequest
		if xml.Unmarshal(body, &req) != nil {
			m.s3Error(w, 400, "MalformedXML", "invalid xml")
			return
		}
		var full []byte
		var mdConcat []byte
		for _, part := range req.Parts {
			data, ok := up.Parts[part.PartNumber]
			if !ok {
				m.s3Error(w, 400, "InvalidPart", "missing part")
				return
			}
			pmd := md5.Sum(data)
			mdConcat = append(mdConcat, pmd[:]...)
			full = append(full, data...)
		}
		combined := md5.Sum(mdConcat)
		etag := fmt.Sprintf("%s-%d", hex.EncodeToString(combined[:]), len(req.Parts))
		m.objects[key] = r2MockObject{
			Data:    full,
			Headers: up.Headers,
			ETag:    etag,
			ModTime: time.Now().UTC(),
		}
		delete(m.uploads, q.Get("uploadId"))
		w.Header().Set("Content-Type", "application/xml")
		_ = xml.NewEncoder(w).Encode(completeMultipartResult{ETag: `"` + etag + `"`})
		return
	}

	if r.Method == http.MethodDelete && q.Get("uploadId") != "" {
		delete(m.uploads, q.Get("uploadId"))
		w.WriteHeader(204)
		return
	}

	switch r.Method {
	case http.MethodPut:
		if m.forbidWrite {
			m.s3Error(w, 403, "AccessDenied", "write forbidden")
			return
		}
		md := md5.Sum(body)
		if cmd5 := r.Header.Get("Content-MD5"); cmd5 != "" && cmd5 != base64.StdEncoding.EncodeToString(md[:]) {
			m.s3Error(w, 400, "BadDigest", "md5 mismatch")
			return
		}
		meta := http.Header{}
		for hk, hv := range r.Header {
			if strings.HasPrefix(strings.ToLower(hk), "x-amz-meta-") {
				meta[hk] = append([]string(nil), hv...)
			}
		}
		etag := hex.EncodeToString(md[:])
		m.objects[key] = r2MockObject{
			Data:    append([]byte(nil), body...),
			Headers: meta,
			ETag:    etag,
			ModTime: time.Now().UTC(),
		}
		w.Header().Set("ETag", `"`+etag+`"`)
		w.WriteHeader(200)
	case http.MethodHead:
		obj, ok := m.objects[key]
		if !ok {
			w.WriteHeader(404)
			return
		}
		for hk, hv := range obj.Headers {
			w.Header()[hk] = append([]string(nil), hv...)
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.Data)))
		w.Header().Set("Last-Modified", obj.ModTime.UTC().Format(http.TimeFormat))
		w.Header().Set("ETag", `"`+obj.ETag+`"`)
		w.WriteHeader(200)
	case http.MethodGet:
		obj, ok := m.objects[key]
		if !ok {
			m.s3Error(w, 404, "NoSuchKey", "key not found")
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.Data)))
		w.Header().Set("ETag", `"`+obj.ETag+`"`)
		data := append([]byte(nil), obj.Data...)
		if m.corruptGet && len(data) > 0 {
			data[0] ^= 0xff
		}
		_, _ = w.Write(data)
	case http.MethodDelete:
		if m.forbidDel {
			m.s3Error(w, 403, "AccessDenied", "delete forbidden")
			return
		}
		delete(m.objects, key)
		w.WriteHeader(204)
	default:
		m.s3Error(w, 405, "MethodNotAllowed", "unsupported")
	}
}

func attachR2Mock(t *testing.T, s *Service, mock *r2MockServer) {
	t.Helper()
	s.r2.vault = &memoryVault{}
	s.r2.client = mock.server.Client()
	s.r2.allowInsecure = true
	s.r2.retryWait = time.Millisecond
}

func r2InputFromMock(mock *r2MockServer, prefix string) R2ConfigInput {
	return R2ConfigInput{
		AccountID:       "cf-account-123",
		AccessKeyID:     mock.accessKey,
		SecretAccessKey: mock.secretKey,
		Bucket:          mock.bucket,
		Endpoint:        mock.server.URL,
		Region:          mock.region,
		Prefix:          prefix,
	}
}

func TestR2ConfigTestAndVaultSecurity(t *testing.T) {
	s := testService(t)
	mock := newR2MockServer(t, "AKIA_TEST_123", "SECRET_KEY_XYZ_456", "cloudforge-backups", "auto")
	attachR2Mock(t, s, mock)

	// Invalid inputs must be rejected without touching vault or SQLite.
	for _, bad := range []R2ConfigInput{
		{AccountID: "bad account", AccessKeyID: "k", SecretAccessKey: "s", Bucket: "bucket-ok", Endpoint: mock.server.URL},
		{AccountID: "acc", AccessKeyID: "k", SecretAccessKey: "s", Bucket: "INVALID_BUCKET", Endpoint: mock.server.URL},
		{AccountID: "acc", AccessKeyID: "k", SecretAccessKey: "s", Bucket: "bucket-ok", Endpoint: "http://example.com"},
		{AccountID: "acc", AccessKeyID: "k", SecretAccessKey: "s", Bucket: "bucket-ok", Endpoint: mock.server.URL, Prefix: "../escape"},
		{AccountID: "acc", AccessKeyID: "", SecretAccessKey: "s", Bucket: "bucket-ok", Endpoint: mock.server.URL},
	} {
		if _, err := s.ConfigureR2(t.Context(), bad); err == nil {
			t.Fatalf("expected invalid R2 config to be rejected: %+v", bad)
		}
	}

	// Wrong secret must fail test and not save.
	wrongSecret := r2InputFromMock(mock, "")
	wrongSecret.SecretAccessKey = "WRONG_SECRET"
	if _, err := s.ConfigureR2(t.Context(), wrongSecret); err == nil {
		t.Fatal("wrong R2 secret accepted")
	}

	// Missing write permission must fail connection test.
	mock.forbidWrite = true
	if _, err := s.TestR2(t.Context(), r2InputFromMock(mock, "")); err == nil {
		t.Fatal("read-only token passed connection test")
	}
	mock.forbidWrite = false

	// Missing delete permission must fail connection test (and cleanup check).
	mock.forbidDel = true
	if _, err := s.TestR2(t.Context(), r2InputFromMock(mock, "")); err == nil {
		t.Fatal("non-deleting token passed connection test")
	}
	mock.forbidDel = false
	mock.mu.Lock()
	mock.objects = map[string]r2MockObject{}
	mock.mu.Unlock()

	// Valid configuration succeeds, cleans up probe object, and hides secrets.
	state, err := s.ConfigureR2(t.Context(), r2InputFromMock(mock, "prod/backups"))
	if err != nil {
		t.Fatalf("ConfigureR2 failed: %v", err)
	}
	if !state.Configured || !state.Verified || !state.HasCredentials || state.Bucket != mock.bucket || state.Prefix != "prod/backups" {
		t.Fatalf("unexpected R2 state: %+v", state)
	}
	mock.mu.Lock()
	remaining := len(mock.objects)
	mock.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("probe object was not cleaned up: %d objects remain", remaining)
	}

	statusJSON, _ := json.Marshal(s.R2Status())
	if strings.Contains(string(statusJSON), mock.accessKey) || strings.Contains(string(statusJSON), mock.secretKey) {
		t.Fatalf("R2Status exposed secrets: %s", statusJSON)
	}
	var dbSetting string
	if err := s.store.DB.QueryRow("SELECT value FROM settings WHERE key=?", r2SettingKey).Scan(&dbSetting); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(dbSetting, mock.accessKey) || strings.Contains(dbSetting, mock.secretKey) {
		t.Fatalf("SQLite settings exposed R2 secrets: %s", dbSetting)
	}

	// Reloading from vault + SQLite restores verified state.
	reloaded := &r2Store{store: s.store, vault: s.r2.vault, client: mock.server.Client(), installation: s.installation, allowInsecure: true}
	reloaded.load()
	if !reloaded.status().Configured || !reloaded.status().Verified || reloaded.creds.AccessKeyID != mock.accessKey || reloaded.creds.SecretAccessKey != mock.secretKey {
		t.Fatalf("reloaded R2 state mismatch: %+v", reloaded.status())
	}

	// Removing R2 clears vault and settings.
	if err := s.RemoveR2(t.Context()); err != nil {
		t.Fatal(err)
	}
	if raw, _ := s.r2.vault.Get(); raw != "" || s.R2Status().Configured {
		t.Fatal("R2 credentials remained after removal")
	}
}

func TestR2UploadMultipartDownloadDeleteRetentionAndRecovery(t *testing.T) {
	s := testService(t)
	mock := newR2MockServer(t, "AKIA_R2_UPLOAD", "SECRET_R2_UPLOAD", "backups-bucket", "auto")
	attachR2Mock(t, s, mock)
	insertSnapshotDB(t, s, "db1", "postgresql")
	insertSnapshotDB(t, s, "db2", "postgresql")

	if _, err := s.ConfigureR2(t.Context(), r2InputFromMock(mock, "prod")); err != nil {
		t.Fatal(err)
	}
	scopeID, err := s.r2.Ready()
	if err != nil {
		t.Fatal(err)
	}

	db1 := databases.Instance{ID: "db1", Name: "Primary PG", Engine: "postgresql"}
	db2 := databases.Instance{ID: "db2", Name: "Secondary PG", Engine: "postgresql"}
	ctx := t.Context()
	folder1, err := s.r2.EnsureFolder(ctx, scopeID, db1, true)
	if err != nil {
		t.Fatal(err)
	}
	folder2, err := s.r2.EnsureFolder(ctx, scopeID, db2, true)
	if err != nil {
		t.Fatal(err)
	}
	expectedPrefix := "prod/cloudforge - Dell Inspiron 15 3520/PostgreSQL - db1"
	if folder1.ID != expectedPrefix {
		t.Fatalf("folder key mismatch: got %q want %q", folder1.ID, expectedPrefix)
	}

	// Single-part upload + same-minute collision protection.
	smallFile, err := os.CreateTemp(t.TempDir(), "small")
	if err != nil {
		t.Fatal(err)
	}
	defer smallFile.Close()
	smallPayload := bytes.Repeat([]byte("r2-small-snapshot-"), 256)
	if _, err := smallFile.Write(smallPayload); err != nil {
		t.Fatal(err)
	}
	smallSum, _ := fingerprint(bytes.NewReader(smallPayload))
	props1 := map[string]string{
		"cfKind": "snapshot", "installation": s.installation, "database": "db1", "engine": "postgresql",
		"snapshot": "snap1111aaaa", "mode": "manual", "format": "zip", "version": "17.9",
		"sha256": smallSum.SHA256, "md5": smallSum.MD5,
	}
	obj1, err := s.r2.Upload(ctx, scopeID, folder1, "snapshot_2026-12-04_14-30.zip", smallFile, smallSum, props1, func(int) {})
	if err != nil {
		t.Fatalf("small R2 upload failed: %v", err)
	}
	if obj1.ID != expectedPrefix+"/snapshot_2026-12-04_14-30.zip" || obj1.Name != "snapshot_2026-12-04_14-30.zip" {
		t.Fatalf("unexpected small object: %+v", obj1)
	}

	props2 := map[string]string{
		"cfKind": "snapshot", "installation": s.installation, "database": "db1", "engine": "postgresql",
		"snapshot": "snap2222bbbb", "mode": "automatic", "format": "zip", "version": "17.9",
		"sha256": smallSum.SHA256, "md5": smallSum.MD5,
	}
	obj2, err := s.r2.Upload(ctx, scopeID, folder1, "snapshot_2026-12-04_14-30.zip", smallFile, smallSum, props2, func(int) {})
	if err != nil {
		t.Fatalf("same-minute R2 upload failed: %v", err)
	}
	if obj2.ID == obj1.ID || obj2.Name != "snapshot_2026-12-04_14-30.zip" {
		t.Fatalf("collision handling failed: %+v", obj2)
	}

	// Multipart upload (>8 MiB) with transient 503 on part 2.
	largeFile, err := os.CreateTemp(t.TempDir(), "large")
	if err != nil {
		t.Fatal(err)
	}
	defer largeFile.Close()
	largePayload := bytes.Repeat([]byte("R2MULTIPARTDATA!"), 1024*1024+512) // ~16 MiB + 8 KiB
	if _, err := largeFile.Write(largePayload); err != nil {
		t.Fatal(err)
	}
	largeSum, _ := fingerprint(bytes.NewReader(largePayload))
	mock.failPart2 = true
	progress := 0
	propsLarge := map[string]string{
		"cfKind": "snapshot", "installation": s.installation, "database": "db1", "engine": "postgresql",
		"snapshot": "snap3333cccc", "mode": "manual", "format": "zip", "version": "17.9",
		"sha256": largeSum.SHA256, "md5": largeSum.MD5,
	}
	largeObj, err := s.r2.Upload(ctx, scopeID, folder1, "snapshot_2026-12-04_14-35.zip", largeFile, largeSum, propsLarge, func(p int) { progress = p })
	if err != nil || progress != 100 || largeObj.Size != largeSum.Size {
		t.Fatalf("multipart upload failed: obj=%+v err=%v progress=%d", largeObj, err, progress)
	}

	// Download integrity verification.
	var downloaded bytes.Buffer
	if err := s.r2.Download(ctx, scopeID, largeObj, &downloaded, func(int) {}); err != nil || !bytes.Equal(downloaded.Bytes(), largePayload) {
		t.Fatalf("R2 download integrity mismatch: %v", err)
	}
	mock.corruptGet = true
	if err := s.r2.Download(ctx, scopeID, largeObj, io.Discard, func(int) {}); err == nil {
		t.Fatal("corrupt R2 download was accepted")
	}
	mock.corruptGet = false

	// Seed db2 and foreign/non-snapshot objects, then verify Recoverable + Retention isolation.
	if _, err := s.r2.Upload(ctx, scopeID, folder2, "snapshot_2026-12-04_12-00.zip", smallFile, smallSum, map[string]string{
		"cfKind": "snapshot", "installation": s.installation, "database": "db2", "engine": "postgresql",
		"snapshot": "otherdb1111", "mode": "manual", "format": "zip", "version": "17.9",
		"sha256": smallSum.SHA256, "md5": smallSum.MD5,
	}, func(int) {}); err != nil {
		t.Fatal(err)
	}
	mock.mu.Lock()
	mock.objects["prod/unrelated-file.zip"] = r2MockObject{Data: []byte("ignore"), ModTime: time.Now().UTC()}
	mock.mu.Unlock()

	rec, err := s.Recoverable(ctx, "owner", "db1")
	if err != nil || len(rec) != 1 || rec[0].DatabaseID != "db2" || rec[0].Provider != ProviderCloudflareR2 {
		t.Fatalf("R2 recoverable mismatch: %+v (%v)", rec, err)
	}

	// Switch db1 to R2 and apply retention limit 2 (db1 currently has 3 snapshots).
	if err := s.SetProvider("owner", "db1", ProviderCloudflareR2); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveSchedule("owner", "db1", Schedule{Frequency: "manual", Limit: 2}, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool {
		j, _ := s.jobStatus("db1")
		return j != nil && j.Status == "success"
	})
	state, err := s.State(ctx, "owner", "db1", true)
	if err != nil || len(state.Snapshots) != 2 || state.Provider != ProviderCloudflareR2 {
		t.Fatalf("R2 retention state: %+v (%v)", state, err)
	}

	// Delete a single snapshot via StartDelete.
	if _, err := s.StartDelete("owner", "db1", ProviderCloudflareR2, state.Snapshots[1].RemoteID, false); err == nil {
		t.Fatal("unconfirmed delete accepted")
	}
	delJob, err := s.StartDelete("owner", "db1", ProviderCloudflareR2, state.Snapshots[1].RemoteID, true)
	if err != nil {
		t.Fatal(err)
	}
	waitForJob(t, s, "db1", delJob.ID)
	state, err = s.State(ctx, "owner", "db1", true)
	if err != nil || len(state.Snapshots) != 1 {
		t.Fatalf("state after StartDelete: %+v (%v)", state, err)
	}

	// Unrelated file and db2 backup must remain untouched.
	mock.mu.Lock()
	_, unrelatedKept := mock.objects["prod/unrelated-file.zip"]
	mock.mu.Unlock()
	if !unrelatedKept {
		t.Fatal("unrelated object in bucket was deleted")
	}
	rec, err = s.Recoverable(ctx, "owner", "db1")
	if err != nil || len(rec) != 1 {
		t.Fatalf("db2 backup affected by db1 retention/delete: %+v (%v)", rec, err)
	}
}

func TestDualProvidersSimultaneousAndSwitching(t *testing.T) {
	s := testService(t)
	putDrive, driveExists := driveFixture(t, s)
	mock := newR2MockServer(t, "AKIA_DUAL", "SECRET_DUAL", "dual-bucket", "auto")
	attachR2Mock(t, s, mock)

	insertSnapshotDB(t, s, "db1", "postgresql")
	insertSnapshotDB(t, s, "db2", "mysql")

	// Default provider for existing/new databases must be Google Drive.
	p1, err := s.databaseProvider("db1")
	if err != nil || p1 != ProviderGoogleDrive {
		t.Fatalf("default provider: %q (%v)", p1, err)
	}

	// Switching to R2 before R2 is configured & verified must fail.
	if err := s.SetProvider("owner", "db1", ProviderCloudflareR2); err == nil {
		t.Fatal("allowed switching to unconfigured R2")
	}

	if _, err := s.ConfigureR2(t.Context(), r2InputFromMock(mock, "")); err != nil {
		t.Fatal(err)
	}

	// Configure db2 on R2 while db1 stays on Google Drive.
	if err := s.SetProvider("owner", "db2", ProviderCloudflareR2); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	db1 := databases.Instance{ID: "db1", Name: "DB1", Engine: "postgresql"}
	driveFolder, err := s.folder(ctx, "google-account", db1, true)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("dual-provider-payload")
	sum, _ := fingerprint(bytes.NewReader(payload))
	driveSnapFile := driveFile{
		ID:      "drive-snap-1",
		Name:    "snapshot_2026-12-04_10-00.zip",
		Parents: []string{driveFolder.ID},
		Created: time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC),
		Size:    sum.Size,
		MD5:     sum.MD5,
		SHA256:  sum.SHA256,
		Props: map[string]string{
			"cfKind": "snapshot", "installation": s.installation, "database": "db1",
			"engine": "postgresql", "mode": "manual", "snapshot": "drive-snap-1",
			"format": "zip", "version": "17.9", "md5": sum.MD5, "sha256": sum.SHA256,
		},
	}
	// Seed Drive mock uploads via upload endpoint so download works too.
	tempUpload, err := os.CreateTemp(t.TempDir(), "drive-up")
	if err != nil {
		t.Fatal(err)
	}
	defer tempUpload.Close()
	if _, err := tempUpload.Write(payload); err != nil {
		t.Fatal(err)
	}
	uploadedDrive, err := s.drive.upload(ctx, "google-account", tempUpload, sum.Size, map[string]any{
		"name": driveSnapFile.Name, "parents": []string{driveFolder.ID}, "appProperties": driveSnapFile.Props,
	}, func(int) {})
	if err != nil {
		t.Fatal(err)
	}
	if !driveExists(uploadedDrive.ID) {
		putDrive(driveSnapFile)
	}

	// Switch db1 from Google Drive to Cloudflare R2; old Drive backup must remain intact.
	if err := s.SetProvider("owner", "db1", ProviderCloudflareR2); err != nil {
		t.Fatal(err)
	}
	if !driveExists(uploadedDrive.ID) {
		t.Fatal("switching provider deleted existing Drive backup")
	}

	// Upload two backups for db1 to R2.
	r2Scope, _ := s.r2.Ready()
	r2Folder, _ := s.r2.EnsureFolder(ctx, r2Scope, db1, true)
	for i, snapID := range []string{"r2-snap-1", "r2-snap-2"} {
		_, err := s.r2.Upload(ctx, r2Scope, r2Folder, fmt.Sprintf("snapshot_2026-12-04_11-0%d.zip", i), tempUpload, sum, map[string]string{
			"cfKind": "snapshot", "installation": s.installation, "database": "db1",
			"engine": "postgresql", "mode": "manual", "snapshot": snapID,
			"format": "zip", "version": "17.9", "md5": sum.MD5, "sha256": sum.SHA256,
		}, func(int) {})
		if err != nil {
			t.Fatal(err)
		}
	}

	// State for db1 must list BOTH R2 backups and the older Drive backup, tagged with their respective providers.
	state, err := s.State(ctx, "owner", "db1", true)
	if err != nil || len(state.Snapshots) != 3 {
		t.Fatalf("expected 3 snapshots across providers, got %+v (%v)", state, err)
	}
	providersSeen := map[string]int{}
	var oldDriveSnap Snapshot
	for _, snap := range state.Snapshots {
		providersSeen[snap.Provider]++
		if snap.Provider == ProviderGoogleDrive {
			oldDriveSnap = snap
		}
	}
	if providersSeen[ProviderCloudflareR2] != 2 || providersSeen[ProviderGoogleDrive] != 1 {
		t.Fatalf("unexpected provider breakdown: %+v", providersSeen)
	}

	// Downloading the old Drive backup still works even though active provider is R2.
	dlPath := filepath.Join(t.TempDir(), oldDriveSnap.Name)
	dlJob, err := s.StartDownloadFrom("owner", "db1", ProviderGoogleDrive, oldDriveSnap.RemoteID, dlPath)
	if err != nil {
		t.Fatal(err)
	}
	waitForJob(t, s, "db1", dlJob.ID)
	gotBytes, err := os.ReadFile(dlPath)
	if err != nil || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("downloaded Drive backup mismatch: %v", err)
	}

	// Reducing limit on db1 (now on R2) to 1 must remove 1 R2 backup and keep the old Drive backup untouched.
	if err := s.SaveSchedule("owner", "db1", Schedule{Frequency: "manual", Limit: 1}, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool {
		j, _ := s.jobStatus("db1")
		return j != nil && j.Status == "success"
	})
	if !driveExists(oldDriveSnap.RemoteID) {
		t.Fatal("R2 retention deleted Google Drive backup")
	}
	state, err = s.State(ctx, "owner", "db1", true)
	if err != nil || len(state.Snapshots) != 2 {
		t.Fatalf("expected 1 R2 + 1 Drive after R2 retention(1), got %+v (%v)", state, err)
	}

	// Deleting the old Drive backup explicitly works.
	delJob, err := s.StartDelete("owner", "db1", ProviderGoogleDrive, oldDriveSnap.RemoteID, true)
	if err != nil {
		t.Fatal(err)
	}
	waitForJob(t, s, "db1", delJob.ID)
	if driveExists(oldDriveSnap.RemoteID) {
		t.Fatal("Drive snapshot still exists after StartDelete")
	}

	// Disconnecting Google Drive leaves db1 & db2 on R2 unaffected.
	s.drive.vault = &memoryVault{}
	if err := s.Disconnect(ctx); err != nil {
		t.Fatal(err)
	}
	state, err = s.State(ctx, "owner", "db1", true)
	if err != nil || state.ListError != "" || len(state.Snapshots) != 1 || state.Snapshots[0].Provider != ProviderCloudflareR2 {
		t.Fatalf("R2 listing affected by Drive disconnect: %+v (%v)", state, err)
	}
}

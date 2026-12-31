package s3

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"omni-dav/internal/config"
	"omni-dav/internal/provider"
)

// mockObject 表示内存 S3 测试桩中的单个对象。
type mockObject struct {
	data    []byte
	modTime time.Time
	etag    string
}

// mockS3Server 实现最小完备的 Path-Style S3 XML 服务端，用于单元测试隔离外部依赖。
type mockS3Server struct {
	mu      sync.Mutex
	buckets map[string]map[string]mockObject
	created map[string]time.Time
	hits    atomic.Int64
	srv     *httptest.Server
}

func newMockS3Server(t *testing.T, buckets ...string) *mockS3Server {
	t.Helper()
	m := &mockS3Server{
		buckets: make(map[string]map[string]mockObject),
		created: make(map[string]time.Time),
	}
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for _, b := range buckets {
		m.buckets[b] = make(map[string]mockObject)
		m.created[b] = now
	}
	m.srv = httptest.NewServer(m)
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockS3Server) putRaw(bucket, key string, data []byte, modTime time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.buckets[bucket]; !ok {
		m.buckets[bucket] = make(map[string]mockObject)
		m.created[bucket] = modTime
	}
	sum := md5.Sum(data)
	m.buckets[bucket][key] = mockObject{
		data:    append([]byte(nil), data...),
		modTime: modTime.UTC(),
		etag:    hex.EncodeToString(sum[:]),
	}
}

func (m *mockS3Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.hits.Add(1)

	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	if trimmed == "" && r.Method == http.MethodGet {
		m.handleListBuckets(w)
		return
	}

	bucket, key, hasSlash := strings.Cut(trimmed, "/")
	if !hasSlash || key == "" {
		switch r.Method {
		case http.MethodHead:
			m.handleHeadBucket(w, bucket)
		case http.MethodGet:
			m.handleListObjectsV2(w, r, bucket)
		case http.MethodPost:
			if r.URL.Query().Has("delete") {
				m.handleDeleteObjects(w, r, bucket)
				return
			}
			http.Error(w, "unsupported post", http.StatusBadRequest)
		default:
			http.Error(w, "unsupported bucket op", http.StatusMethodNotAllowed)
		}
		return
	}

	switch r.Method {
	case http.MethodHead:
		m.handleHeadObject(w, bucket, key)
	case http.MethodGet:
		m.handleGetObject(w, r, bucket, key)
	case http.MethodPut:
		if copySrc := r.Header.Get("X-Amz-Copy-Source"); copySrc != "" {
			m.handleCopyObject(w, bucket, key, copySrc)
			return
		}
		m.handlePutObject(w, r, bucket, key)
	case http.MethodDelete:
		m.handleDeleteObject(w, bucket, key)
	default:
		http.Error(w, "unsupported object op", http.StatusMethodNotAllowed)
	}
}

func writeS3Error(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, msg)
}

func (m *mockS3Server) handleListBuckets(w http.ResponseWriter) {
	m.mu.Lock()
	names := make([]string, 0, len(m.buckets))
	for name := range m.buckets {
		names = append(names, name)
	}
	sort.Strings(names)
	var buf strings.Builder
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Buckets>`)
	for _, name := range names {
		ts := m.created[name].UTC().Format(time.RFC3339)
		fmt.Fprintf(&buf, `<Bucket><Name>%s</Name><CreationDate>%s</CreationDate></Bucket>`, name, ts)
	}
	buf.WriteString(`</Buckets></ListAllMyBucketsResult>`)
	m.mu.Unlock()

	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, buf.String())
}

func (m *mockS3Server) handleHeadBucket(w http.ResponseWriter, bucket string) {
	m.mu.Lock()
	_, ok := m.buckets[bucket]
	m.mu.Unlock()
	if !ok {
		writeS3Error(w, http.StatusNotFound, "NoSuchBucket", "bucket does not exist")
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (m *mockS3Server) handleListObjectsV2(w http.ResponseWriter, r *http.Request, bucket string) {
	m.mu.Lock()
	objs, ok := m.buckets[bucket]
	if !ok {
		m.mu.Unlock()
		writeS3Error(w, http.StatusNotFound, "NoSuchBucket", "bucket does not exist")
		return
	}

	prefix := r.URL.Query().Get("prefix")
	delim := r.URL.Query().Get("delimiter")
	maxKeys := 1000
	if rawMax := r.URL.Query().Get("max-keys"); rawMax != "" {
		if parsed, err := strconv.Atoi(rawMax); err == nil && parsed > 0 {
			maxKeys = parsed
		}
	}

	keys := make([]string, 0, len(objs))
	for k := range objs {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	type contentItem struct {
		key string
		obj mockObject
	}
	var contents []contentItem
	commonSet := make(map[string]struct{})
	var commonPrefixes []string

	for _, k := range keys {
		if len(contents)+len(commonPrefixes) >= maxKeys {
			break
		}
		rest := strings.TrimPrefix(k, prefix)
		if delim != "" {
			if idx := strings.Index(rest, delim); idx >= 0 {
				// 目录自身占位对象（rest == ""）保留在 Contents，子目录前缀归入 CommonPrefixes。
				if idx == len(rest)-len(delim) && rest == delim {
					contents = append(contents, contentItem{key: k, obj: objs[k]})
					continue
				}
				cp := prefix + rest[:idx+len(delim)]
				if _, seen := commonSet[cp]; !seen {
					commonSet[cp] = struct{}{}
					commonPrefixes = append(commonPrefixes, cp)
				}
				// 同时若该子目录本身是 0 字节占位对象，一并放入 Contents 以验证去重逻辑。
				if k == cp {
					contents = append(contents, contentItem{key: k, obj: objs[k]})
				}
				continue
			}
		}
		contents = append(contents, contentItem{key: k, obj: objs[k]})
	}
	m.mu.Unlock()

	var buf strings.Builder
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
	fmt.Fprintf(&buf, `<Name>%s</Name><Prefix>%s</Prefix><KeyCount>%d</KeyCount><MaxKeys>%d</MaxKeys><IsTruncated>false</IsTruncated>`,
		bucket, xmlEscape(prefix), len(contents)+len(commonPrefixes), maxKeys)
	for _, c := range contents {
		fmt.Fprintf(&buf, `<Contents><Key>%s</Key><LastModified>%s</LastModified><ETag>"%s"</ETag><Size>%d</Size></Contents>`,
			xmlEscape(c.key), c.obj.modTime.UTC().Format(time.RFC3339), c.obj.etag, len(c.obj.data))
	}
	for _, cp := range commonPrefixes {
		fmt.Fprintf(&buf, `<CommonPrefixes><Prefix>%s</Prefix></CommonPrefixes>`, xmlEscape(cp))
	}
	buf.WriteString(`</ListBucketResult>`)

	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, buf.String())
}

func (m *mockS3Server) handleHeadObject(w http.ResponseWriter, bucket, key string) {
	m.mu.Lock()
	objs, ok := m.buckets[bucket]
	if !ok {
		m.mu.Unlock()
		writeS3Error(w, http.StatusNotFound, "NoSuchBucket", "bucket not found")
		return
	}
	obj, exists := objs[key]
	m.mu.Unlock()
	if !exists {
		writeS3Error(w, http.StatusNotFound, "NoSuchKey", "key not found")
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
	w.Header().Set("ETag", `"`+obj.etag+`"`)
	w.Header().Set("Last-Modified", obj.modTime.UTC().Format(http.TimeFormat))
	w.WriteHeader(http.StatusOK)
}

func (m *mockS3Server) handleGetObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	m.mu.Lock()
	objs, ok := m.buckets[bucket]
	if !ok {
		m.mu.Unlock()
		writeS3Error(w, http.StatusNotFound, "NoSuchBucket", "bucket not found")
		return
	}
	obj, exists := objs[key]
	m.mu.Unlock()
	if !exists {
		writeS3Error(w, http.StatusNotFound, "NoSuchKey", "key not found")
		return
	}

	w.Header().Set("ETag", `"`+obj.etag+`"`)
	w.Header().Set("Last-Modified", obj.modTime.UTC().Format(http.TimeFormat))

	if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
		spec := strings.TrimPrefix(rng, "bytes=")
		startStr, endStr, _ := strings.Cut(spec, "-")
		start, err1 := strconv.Atoi(startStr)
		end, err2 := strconv.Atoi(endStr)
		if err1 != nil || err2 != nil || start < 0 || end >= len(obj.data) || start > end {
			writeS3Error(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "invalid range")
			return
		}
		slice := obj.data[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(obj.data)))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(slice)
		return
	}

	w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(obj.data)
}

func (m *mockS3Server) handlePutObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	data, err := readS3Body(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	m.mu.Lock()
	objs, ok := m.buckets[bucket]
	if !ok {
		m.mu.Unlock()
		writeS3Error(w, http.StatusNotFound, "NoSuchBucket", "bucket not found")
		return
	}
	sum := md5.Sum(data)
	etag := hex.EncodeToString(sum[:])
	objs[key] = mockObject{
		data:    data,
		modTime: time.Now().UTC(),
		etag:    etag,
	}
	m.mu.Unlock()

	w.Header().Set("ETag", `"`+etag+`"`)
	w.WriteHeader(http.StatusOK)
}

func (m *mockS3Server) handleCopyObject(w http.ResponseWriter, dstBucket, dstKey, copySrc string) {
	unescaped, err := url.PathUnescape(strings.TrimPrefix(copySrc, "/"))
	if err != nil {
		writeS3Error(w, http.StatusBadRequest, "InvalidArgument", err.Error())
		return
	}
	srcBucket, srcKey, ok := strings.Cut(unescaped, "/")
	if !ok {
		writeS3Error(w, http.StatusBadRequest, "InvalidArgument", "bad copy source")
		return
	}

	m.mu.Lock()
	srcObjs, ok := m.buckets[srcBucket]
	if !ok {
		m.mu.Unlock()
		writeS3Error(w, http.StatusNotFound, "NoSuchBucket", "source bucket not found")
		return
	}
	srcObj, exists := srcObjs[srcKey]
	if !exists {
		m.mu.Unlock()
		writeS3Error(w, http.StatusNotFound, "NoSuchKey", "source key not found")
		return
	}
	dstObjs, ok := m.buckets[dstBucket]
	if !ok {
		m.mu.Unlock()
		writeS3Error(w, http.StatusNotFound, "NoSuchBucket", "dest bucket not found")
		return
	}
	now := time.Now().UTC()
	dstObjs[dstKey] = mockObject{
		data:    append([]byte(nil), srcObj.data...),
		modTime: now,
		etag:    srcObj.etag,
	}
	m.mu.Unlock()

	w.Header().Set("Content-Type", "application/xml")
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><CopyObjectResult><LastModified>%s</LastModified><ETag>"%s"</ETag></CopyObjectResult>`,
		now.Format(time.RFC3339), srcObj.etag)
}

func (m *mockS3Server) handleDeleteObject(w http.ResponseWriter, bucket, key string) {
	m.mu.Lock()
	if objs, ok := m.buckets[bucket]; ok {
		delete(objs, key)
	}
	m.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (m *mockS3Server) handleDeleteObjects(w http.ResponseWriter, r *http.Request, bucket string) {
	type delObj struct {
		Key string `xml:"Key"`
	}
	type delReq struct {
		Objects []delObj `xml:"Object"`
	}
	var req delReq
	if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
		writeS3Error(w, http.StatusBadRequest, "MalformedXML", err.Error())
		return
	}

	m.mu.Lock()
	objs, ok := m.buckets[bucket]
	if !ok {
		m.mu.Unlock()
		writeS3Error(w, http.StatusNotFound, "NoSuchBucket", "bucket not found")
		return
	}
	var buf strings.Builder
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8"?><DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
	for _, o := range req.Objects {
		delete(objs, o.Key)
		fmt.Fprintf(&buf, `<Deleted><Key>%s</Key></Deleted>`, xmlEscape(o.Key))
	}
	buf.WriteString(`</DeleteResult>`)
	m.mu.Unlock()

	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, buf.String())
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// readS3Body 读取对象上传请求体，兼容 minio-go 默认的 STREAMING-AWS4 chunked 编码。
func readS3Body(r *http.Request) ([]byte, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		return raw, nil
	}
	var out bytes.Buffer
	rem := raw
	for len(rem) > 0 {
		nl := bytes.Index(rem, []byte("\r\n"))
		if nl < 0 {
			break
		}
		header := string(rem[:nl])
		sizeHex, _, _ := strings.Cut(header, ";")
		sz, parseErr := strconv.ParseInt(strings.TrimSpace(sizeHex), 16, 64)
		if parseErr != nil {
			return nil, parseErr
		}
		rem = rem[nl+2:]
		if sz == 0 {
			break
		}
		if int64(len(rem)) < sz {
			return nil, io.ErrUnexpectedEOF
		}
		out.Write(rem[:sz])
		rem = rem[sz:]
		if bytes.HasPrefix(rem, []byte("\r\n")) {
			rem = rem[2:]
		}
	}
	return out.Bytes(), nil
}

func boolPtr(v bool) *bool { return &v }

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestSingleBucketOperationsAndPrefix(t *testing.T) {
	mock := newMockS3Server(t, "media")
	baseTime := time.Date(2026, 4, 1, 8, 0, 0, 0, time.UTC)
	mock.putRaw("media", "team/hello.txt", []byte("0123456789abcdef"), baseTime)
	mock.putRaw("media", "team/empty.txt", nil, baseTime)
	// 同时构造目录占位对象与子文件，验证 List 跳过自身占位并合并去重。
	mock.putRaw("media", "team/sub/", nil, baseTime)
	mock.putRaw("media", "team/sub/nested.txt", []byte("nested-body"), baseTime)
	mock.putRaw("media", "team/virtual/only-child.txt", []byte("v"), baseTime)

	p, err := New(config.S3Config{
		Endpoint:  mock.srv.URL,
		AccessKey: "test-ak",
		SecretKey: "test-sk",
		Region:    "us-east-1",
		Bucket:    "media",
		Prefix:    "team",
		PathStyle: boolPtr(true),
	}, discardLogger())
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	if p.Name() != "s3" {
		t.Fatalf("Name() = %q, want s3", p.Name())
	}

	ctx := context.Background()

	// 1. Stat 根路径、文件、占位目录、虚拟目录与 404。
	rootEnt, err := p.Stat(ctx, "/")
	if err != nil || !rootEnt.IsDir || rootEnt.Path != "/" {
		t.Fatalf("Stat(/) = (%+v, %v), want dir /", rootEnt, err)
	}
	fileEnt, err := p.Stat(ctx, "/hello.txt")
	if err != nil || fileEnt.IsDir || fileEnt.Size != 16 || fileEnt.Path != "/hello.txt" {
		t.Fatalf("Stat(/hello.txt) = (%+v, %v)", fileEnt, err)
	}
	dirEnt, err := p.Stat(ctx, "/virtual")
	if err != nil || !dirEnt.IsDir || dirEnt.Path != "/virtual" {
		t.Fatalf("Stat(/virtual) = (%+v, %v), want virtual dir", dirEnt, err)
	}
	_, err = p.Stat(ctx, "/does-not-exist.txt")
	if !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("Stat(404) err = %v, want ErrNotFound", err)
	}
	// 404 严禁触发熔断。
	if st := p.BreakerStatus(); st.State != provider.BreakerClosed || st.ConsecutiveFailures != 0 {
		t.Fatalf("404 unexpectedly affected breaker: %+v", st)
	}

	// 2. List 根目录（非递归、目录去尾斜杠、去重 sub/）。
	entries, err := p.List(ctx, "/")
	if err != nil {
		t.Fatalf("List(/) failed: %v", err)
	}
	byName := make(map[string]provider.Entry, len(entries))
	for _, e := range entries {
		if _, dup := byName[e.Name]; dup {
			t.Fatalf("duplicate entry %q in List(/)", e.Name)
		}
		byName[e.Name] = e
	}
	if len(byName) != 4 {
		t.Fatalf("List(/) count = %d (%+v), want 4", len(byName), entries)
	}
	if !byName["sub"].IsDir || byName["sub"].Path != "/sub" {
		t.Fatalf("unexpected sub entry: %+v", byName["sub"])
	}
	if !byName["virtual"].IsDir || byName["virtual"].Path != "/virtual" {
		t.Fatalf("unexpected virtual entry: %+v", byName["virtual"])
	}

	// List 子目录必须跳过自身占位 "team/sub/"。
	subEntries, err := p.List(ctx, "/sub")
	if err != nil || len(subEntries) != 1 || subEntries[0].Name != "nested.txt" {
		t.Fatalf("List(/sub) = (%+v, %v), want [nested.txt]", subEntries, err)
	}

	// 3. Open 全量读取、Range 读取与 0 字节文件读取。
	rc, ent, err := p.Open(ctx, "/hello.txt", 0, -1)
	if err != nil {
		t.Fatalf("Open(full) failed: %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "0123456789abcdef" || ent.Size != 16 {
		t.Fatalf("Open(full) = %q (size=%d)", string(data), ent.Size)
	}

	rc, _, err = p.Open(ctx, "/hello.txt", 4, 6)
	if err != nil {
		t.Fatalf("Open(range) failed: %v", err)
	}
	data, _ = io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "456789" {
		t.Fatalf("Open(range 4,6) = %q, want 456789", string(data))
	}

	rc, _, err = p.Open(ctx, "/empty.txt", 0, -1)
	if err != nil {
		t.Fatalf("Open(empty) failed: %v", err)
	}
	data, _ = io.ReadAll(rc)
	_ = rc.Close()
	if len(data) != 0 {
		t.Fatalf("Open(empty) len = %d, want 0", len(data))
	}

	// 4. Put、Mkdir、Copy、Move、Remove。
	putPayload := []byte("uploaded-stream-payload")
	putEnt, err := p.Put(ctx, "/new.txt", bytes.NewReader(putPayload), int64(len(putPayload)), baseTime)
	if err != nil || putEnt.Size != int64(len(putPayload)) {
		t.Fatalf("Put() = (%+v, %v)", putEnt, err)
	}
	if err := p.Mkdir(ctx, "/created-dir"); err != nil {
		t.Fatalf("Mkdir() failed: %v", err)
	}
	if ent, err := p.Stat(ctx, "/created-dir"); err != nil || !ent.IsDir {
		t.Fatalf("Stat(/created-dir) = (%+v, %v)", ent, err)
	}

	// 单文件 Copy + Move。
	if err := p.Copy(ctx, "/new.txt", "/copied.txt"); err != nil {
		t.Fatalf("Copy(file) failed: %v", err)
	}
	if err := p.Move(ctx, "/copied.txt", "/moved.txt"); err != nil {
		t.Fatalf("Move(file) failed: %v", err)
	}
	if _, err := p.Stat(ctx, "/copied.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("moved source still exists: %v", err)
	}
	if ent, err := p.Stat(ctx, "/moved.txt"); err != nil || ent.Size != int64(len(putPayload)) {
		t.Fatalf("Stat(/moved.txt) = (%+v, %v)", ent, err)
	}

	// 目录递归 Copy + Remove。
	if err := p.Copy(ctx, "/sub", "/sub-copy"); err != nil {
		t.Fatalf("Copy(dir) failed: %v", err)
	}
	if ent, err := p.Stat(ctx, "/sub-copy/nested.txt"); err != nil || ent.Size != 11 {
		t.Fatalf("Stat(/sub-copy/nested.txt) = (%+v, %v)", ent, err)
	}
	if err := p.Remove(ctx, "/sub-copy"); err != nil {
		t.Fatalf("Remove(dir) failed: %v", err)
	}
	if _, err := p.Stat(ctx, "/sub-copy/nested.txt"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("removed dir child still exists: %v", err)
	}
	if err := p.Remove(ctx, "/moved.txt"); err != nil {
		t.Fatalf("Remove(file) failed: %v", err)
	}
	if err := p.Remove(ctx, "/nonexistent"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("Remove(404) err = %v, want ErrNotFound", err)
	}

	// 根路径禁止写操作。
	if err := p.Mkdir(ctx, "/"); !errors.Is(err, provider.ErrNotSupported) {
		t.Fatalf("Mkdir(/) err = %v, want ErrNotSupported", err)
	}
	if err := p.Remove(ctx, "/"); !errors.Is(err, provider.ErrNotSupported) {
		t.Fatalf("Remove(/) err = %v, want ErrNotSupported", err)
	}
}

func TestMultiBucketMode(t *testing.T) {
	mock := newMockS3Server(t, "alpha", "beta")
	now := time.Date(2026, 4, 1, 9, 0, 0, 0, time.UTC)
	mock.putRaw("alpha", "doc.txt", []byte("alpha-doc"), now)

	p, err := New(config.S3Config{
		Endpoint:  mock.srv.URL,
		AccessKey: "ak",
		SecretKey: "sk",
		Region:    "us-east-1",
		PathStyle: boolPtr(true),
	}, discardLogger())
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	ctx := context.Background()

	// "/" 列举所有桶。
	buckets, err := p.List(ctx, "/")
	if err != nil || len(buckets) != 2 || buckets[0].Name != "alpha" || buckets[1].Name != "beta" {
		t.Fatalf("List(/) = (%+v, %v), want [alpha, beta]", buckets, err)
	}

	// Stat 桶存在与不存在。
	ent, err := p.Stat(ctx, "/alpha")
	if err != nil || !ent.IsDir || ent.Path != "/alpha" {
		t.Fatalf("Stat(/alpha) = (%+v, %v)", ent, err)
	}
	if _, err := p.Stat(ctx, "/no-such-bucket"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("Stat(/no-such-bucket) err = %v, want ErrNotFound", err)
	}

	// 跨桶 Copy 与桶内读取。
	if err := p.Copy(ctx, "/alpha/doc.txt", "/beta/doc-copy.txt"); err != nil {
		t.Fatalf("cross-bucket Copy failed: %v", err)
	}
	rc, _, err := p.Open(ctx, "/beta/doc-copy.txt", 0, -1)
	if err != nil {
		t.Fatalf("Open(/beta/doc-copy.txt) failed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "alpha-doc" {
		t.Fatalf("cross-bucket content = %q, want alpha-doc", string(got))
	}

	// 桶根与挂载根拒绝写操作。
	for _, fn := range []struct {
		name string
		call func() error
	}{
		{"Mkdir /", func() error { return p.Mkdir(ctx, "/") }},
		{"Mkdir /alpha", func() error { return p.Mkdir(ctx, "/alpha") }},
		{"Remove /alpha", func() error { return p.Remove(ctx, "/alpha") }},
		{"Move /alpha", func() error { return p.Move(ctx, "/alpha", "/beta") }},
		{"Copy /alpha", func() error { return p.Copy(ctx, "/alpha", "/beta") }},
	} {
		if err := fn.call(); !errors.Is(err, provider.ErrNotSupported) {
			t.Fatalf("%s err = %v, want ErrNotSupported", fn.name, err)
		}
	}
}

func TestPassiveBreakerFastFailAndExponentialBackoff(t *testing.T) {
	var hits atomic.Int64
	// 构造立即超时挂起的测试服务端，模拟内网 S3 不可达。
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(unblock)
		srv.Close()
	}()

	var clockMu sync.Mutex
	curTime := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		curTime = curTime.Add(d)
		clockMu.Unlock()
	}

	p, err := newWithClock(config.S3Config{
		Endpoint:              srv.URL,
		AccessKey:             "ak",
		SecretKey:             "sk",
		Region:                "us-east-1",
		Bucket:                "test-bucket",
		PathStyle:             boolPtr(true),
		ConnectTimeout:        "150ms",
		ResponseHeaderTimeout: "150ms",
		CooldownInitial:       "30s",
		CooldownMax:           "180s",
		FailureThreshold:      1,
	}, discardLogger(), nowFn)
	if err != nil {
		t.Fatalf("newWithClock() failed: %v", err)
	}

	ctx := context.Background()

	// 第 1 次请求在 ResponseHeaderTimeout 内触发熔断，冷却期 30s。
	start := time.Now()
	_, err = p.List(ctx, "/")
	elapsed := time.Since(start)
	if !errors.Is(err, provider.ErrUnavailable) {
		t.Fatalf("first List err = %v, want ErrUnavailable", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("first List took %s, expected fast timeout", elapsed)
	}
	var uErr *provider.UnavailableError
	if !errors.As(err, &uErr) || uErr.RetryAfter != 30*time.Second {
		t.Fatalf("first UnavailableError = %+v, want RetryAfter=30s", uErr)
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream hits = %d, want 1 (SDK must not retry)", hits.Load())
	}

	// 冷却期内多次调用必须在 <10ms 内快速失败且上游命中数为 0。
	advance(10 * time.Second)
	ffStart := time.Now()
	_, err = p.List(ctx, "/")
	ffElapsed := time.Since(ffStart)
	if !errors.Is(err, provider.ErrUnavailable) {
		t.Fatalf("cooldown List err = %v, want ErrUnavailable", err)
	}
	if ffElapsed >= 10*time.Millisecond {
		t.Fatalf("fast-fail took %s, want <10ms", ffElapsed)
	}
	if hits.Load() != 1 {
		t.Fatalf("cooldown call hit upstream: hits=%d, want 1", hits.Load())
	}
	st := p.BreakerStatus()
	if st.State != provider.BreakerOpen || st.RetryAfterSeconds != 20 || st.ConsecutiveFailures != 1 {
		t.Fatalf("BreakerStatus = %+v, want open/20s/1", st)
	}

	// 指数退避验证：30s -> 60s -> 120s -> cap 180s。
	expectedCooldowns := []time.Duration{
		60 * time.Second,
		120 * time.Second,
		180 * time.Second,
		180 * time.Second,
	}
	advance(20 * time.Second) // 到达第 1 次冷却终点（累计 +30s）
	for i, wantCD := range expectedCooldowns {
		_, err = p.List(ctx, "/")
		if !errors.As(err, &uErr) || uErr.RetryAfter != wantCD {
			t.Fatalf("step %d: RetryAfter = %v (err=%v), want %s", i, uErr, err, wantCD)
		}
		advance(wantCD)
	}
}

func TestPassiveBreakerHalfOpenCoalescingAndRecovery(t *testing.T) {
	var hits atomic.Int64
	var failMode atomic.Bool
	failMode.Store(true)

	probeStarted := make(chan struct{}, 1)
	releaseProbe := make(chan struct{})
	var gateActive atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if gateActive.Load() {
			select {
			case probeStarted <- struct{}{}:
			default:
			}
			<-releaseProbe
		}
		if failMode.Load() {
			// 劫持并立即断开连接，触发 EOF/reset 传输层错误。
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					_ = conn.Close()
					return
				}
			}
			http.Error(w, "boom", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>b</Name><IsTruncated>false</IsTruncated></ListBucketResult>`)
	}))
	defer srv.Close()

	var clockMu sync.Mutex
	curTime := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		curTime = curTime.Add(d)
		clockMu.Unlock()
	}

	p, err := newWithClock(config.S3Config{
		Endpoint:              srv.URL,
		AccessKey:             "ak",
		SecretKey:             "sk",
		Region:                "us-east-1",
		Bucket:                "test-bucket",
		PathStyle:             boolPtr(true),
		ConnectTimeout:        "500ms",
		ResponseHeaderTimeout: "500ms",
		CooldownInitial:       "30s",
		CooldownMax:           "5m",
		FailureThreshold:      1,
	}, discardLogger(), nowFn)
	if err != nil {
		t.Fatalf("newWithClock() failed: %v", err)
	}

	ctx := context.Background()
	// 触发首次熔断。
	if _, err := p.List(ctx, "/"); !errors.Is(err, provider.ErrUnavailable) {
		t.Fatalf("initial List err = %v, want ErrUnavailable", err)
	}
	hitsBefore := hits.Load()

	// 推进时间跨过冷却期，开启并发探测门控。
	advance(31 * time.Second)
	gateActive.Store(true)

	const concurrency = 8
	errs := make(chan error, concurrency)
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, callErr := p.List(ctx, "/")
			errs <- callErr
		}()
	}

	// 等待唯一半开探测进入服务端，稍等片刻确认其余 7 个并发请求被合流阻塞而非打到上游。
	<-probeStarted
	time.Sleep(30 * time.Millisecond)
	if gotHits := hits.Load() - hitsBefore; gotHits != 1 {
		t.Fatalf("half-open concurrent hits = %d, want exactly 1", gotHits)
	}

	// 放行探测并使其失败：所有 8 个并发请求都应返回 ErrUnavailable，且上游仅被探测 1 次。
	close(releaseProbe)
	wg.Wait()
	close(errs)
	for e := range errs {
		if !errors.Is(e, provider.ErrUnavailable) {
			t.Fatalf("coalesced caller err = %v, want ErrUnavailable", e)
		}
	}
	if gotHits := hits.Load() - hitsBefore; gotHits != 1 {
		t.Fatalf("total hits after failed half-open = %d, want 1", gotHits)
	}

	// 再次推进过 60s 冷却期并恢复服务端：探测成功后熔断器必须重置为 Closed。
	gateActive.Store(false)
	failMode.Store(false)
	advance(61 * time.Second)

	if _, err := p.List(ctx, "/"); err != nil {
		t.Fatalf("recovery List failed: %v", err)
	}
	st := p.BreakerStatus()
	if st.State != provider.BreakerClosed || st.ConsecutiveFailures != 0 || st.LastError != "" {
		t.Fatalf("BreakerStatus after recovery = %+v, want closed/0/empty", st)
	}
}

func TestPassiveBreakerIgnoresCallerCancel(t *testing.T) {
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(unblock)
		srv.Close()
	}()

	p, err := New(config.S3Config{
		Endpoint:              srv.URL,
		AccessKey:             "ak",
		SecretKey:             "sk",
		Region:                "us-east-1",
		Bucket:                "test-bucket",
		PathStyle:             boolPtr(true),
		ConnectTimeout:        "2s",
		ResponseHeaderTimeout: "2s",
		CooldownInitial:       "30s",
		CooldownMax:           "5m",
		FailureThreshold:      1,
	}, discardLogger())
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()

	_, err = p.List(ctx, "/")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled List err = %v, want context.Canceled", err)
	}
	if st := p.BreakerStatus(); st.State != provider.BreakerClosed || st.ConsecutiveFailures != 0 {
		t.Fatalf("caller cancel must not trip breaker: %+v", st)
	}
}

package template

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenListTeam/wopan-sdk-go"
)

const uploadTestAccessToken = "0123456789abcdef"

type capturedUpload struct {
	ctx    context.Context
	header http.Header
	raw    []byte
	path   string
}

type uploadRecorder struct {
	mu   sync.Mutex
	reqs []capturedUpload
}

func (r *uploadRecorder) add(c capturedUpload) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, c)
	return len(r.reqs)
}

func (r *uploadRecorder) snapshot() []capturedUpload {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]capturedUpload(nil), r.reqs...)
}

func startUploadServer(t *testing.T, respond func(call int, c capturedUpload) (int, string)) (*httptest.Server, *uploadRecorder) {
	t.Helper()
	rec := &uploadRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read upload body: %v", err)
		}
		c := capturedUpload{ctx: r.Context(), header: r.Header.Clone(), raw: raw, path: r.URL.Path}
		call := rec.add(c)
		status, body := respond(call, c)
		if status == 0 {
			status = http.StatusOK
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

// parseUploadMultipart decodes a captured upload2C request without touching
// *testing.T, so it is safe to call from the test server's handler goroutine.
func parseUploadMultipart(contentType string, raw []byte) (map[string]string, string, []byte, error) {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, "", nil, fmt.Errorf("parse content type %q: %w", contentType, err)
	}
	if mediaType != "multipart/form-data" {
		return nil, "", nil, fmt.Errorf("content type = %q, want multipart/form-data", mediaType)
	}
	mr := multipart.NewReader(bytes.NewReader(raw), params["boundary"])
	fields := map[string]string{}
	var fileName string
	var data []byte
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, "", nil, fmt.Errorf("read multipart part: %w", err)
		}
		body, err := io.ReadAll(part)
		if err != nil {
			return nil, "", nil, fmt.Errorf("read multipart part %q: %w", part.FormName(), err)
		}
		if part.FormName() == "file" {
			fileName = part.FileName()
			data = body
		} else {
			fields[part.FormName()] = string(body)
		}
	}
	return fields, fileName, data, nil
}

func parseCapturedUpload(t *testing.T, c capturedUpload) (map[string]string, string, []byte) {
	t.Helper()
	fields, fileName, data, err := parseUploadMultipart(c.header.Get("Content-Type"), c.raw)
	if err != nil {
		t.Fatal(err)
	}
	return fields, fileName, data
}

func decryptWoHomeParamForTest(t *testing.T, token, enc string) map[string]any {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		t.Fatalf("decode fileInfo base64: %v", err)
	}
	block, err := aes.NewCipher([]byte(token[:16]))
	if err != nil {
		t.Fatalf("create cipher: %v", err)
	}
	out := make([]byte, len(raw))
	cipher.NewCBCDecrypter(block, []byte(woHomeCryptoIV)).CryptBlocks(out, raw)
	if len(out) == 0 {
		t.Fatal("empty fileInfo ciphertext")
	}
	pad := int(out[len(out)-1])
	if pad <= 0 || pad > aes.BlockSize || pad > len(out) {
		t.Fatalf("invalid padding %d", pad)
	}
	out = out[:len(out)-pad]
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("decode fileInfo json: %v (%q)", err, out)
	}
	return m
}

func newUploadTestDriver(zoneURL string) *Wopan {
	d := &Wopan{}
	d.setTokens(uploadTestAccessToken, "refresh")
	d.client = wopan.DefaultWithRefreshToken("refresh")
	d.client.SetAccessToken(uploadTestAccessToken)
	d.client.ZoneURL = zoneURL
	d.uploadClient = newUploadHTTPClient()
	return d
}

func TestUploadSinglePart(t *testing.T) {
	srv, rec := startUploadServer(t, func(call int, c capturedUpload) (int, string) {
		return http.StatusOK, `{"code":"0000","data":{"fid":"FID1","wcFileId":"WC1"},"msg":"上传成功"}`
	})
	d := newUploadTestDriver(srv.URL)

	modTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var progress []float64
	up := func(p float64) { progress = append(progress, p) }
	req := uploadRequest{
		dirID:     "dir-1",
		name:      "hello.txt",
		size:      5,
		modTime:   modTime,
		spaceType: wopan.SpaceTypePersonal,
		fileType:  "5",
	}
	err := d.uploadFile(context.Background(), req, func() (io.Reader, error) {
		return bytes.NewReader([]byte("hello")), nil
	}, up)
	if err != nil {
		t.Fatalf("uploadFile returned error: %v", err)
	}

	reqs := rec.snapshot()
	if len(reqs) != 1 {
		t.Fatalf("got %d upload requests, want 1", len(reqs))
	}
	c := reqs[0]
	if c.path != "/openapi/client/upload2C" {
		t.Fatalf("upload path = %q", c.path)
	}
	if got := c.header.Get("Origin"); got != "https://pan.wo.cn" {
		t.Fatalf("Origin = %q", got)
	}
	if got := c.header.Get("Referer"); got != "https://pan.wo.cn/" {
		t.Fatalf("Referer = %q", got)
	}
	if got := c.header.Get("User-Agent"); got != wopan.DefaultUA {
		t.Fatalf("User-Agent = %q", got)
	}

	fields, fileName, data := parseCapturedUpload(t, c)
	if fileName != "hello.txt" {
		t.Fatalf("file field name = %q", fileName)
	}
	if string(data) != "hello" {
		t.Fatalf("file data = %q, want hello", data)
	}
	wantFields := map[string]string{
		"accessToken": uploadTestAccessToken,
		"fileName":    "hello.txt",
		"psToken":     "undefined",
		"fileSize":    "5",
		"totalPart":   "1",
		"channel":     "wocloud",
		"directoryId": "dir-1",
		"partSize":    "5",
		"partIndex":   "1",
	}
	for k, want := range wantFields {
		if fields[k] != want {
			t.Errorf("field %s = %q, want %q", k, fields[k], want)
		}
	}
	if !strings.Contains(fields["uniqueId"], "_") || len(fields["uniqueId"]) < 10 {
		t.Fatalf("uniqueId = %q, want timestamp_random", fields["uniqueId"])
	}

	fileInfo := decryptWoHomeParamForTest(t, uploadTestAccessToken, fields["fileInfo"])
	if fileInfo["spaceType"] != "0" || fileInfo["directoryId"] != "dir-1" || fileInfo["fileName"] != "hello.txt" {
		t.Fatalf("unexpected fileInfo: %#v", fileInfo)
	}
	if fileInfo["fileSize"] != float64(5) || fileInfo["fileType"] != "5" {
		t.Fatalf("unexpected fileInfo size/type: %#v", fileInfo)
	}
	if fileInfo["shootingTime"] != "20260102110405" {
		t.Fatalf("shootingTime = %v, want 20260102110405 (UTC+8)", fileInfo["shootingTime"])
	}
	if _, ok := fileInfo["familyId"]; ok {
		t.Fatalf("personal upload must not carry familyId: %#v", fileInfo)
	}
	if batchNo, _ := fileInfo["batchNo"].(string); len(batchNo) != 14 {
		t.Fatalf("batchNo = %v, want 14-digit timestamp", fileInfo["batchNo"])
	}
	if len(progress) == 0 || progress[len(progress)-1] != 100 {
		t.Fatalf("progress = %v, want last value 100", progress)
	}
}

func TestUploadMultiPartRetriesFailedPart(t *testing.T) {
	oldChunk := uploadChunkSize
	oldDelay := uploadRetryDelay
	uploadChunkSize = 4
	uploadRetryDelay = func(int, int64) time.Duration { return time.Millisecond }
	defer func() {
		uploadChunkSize = oldChunk
		uploadRetryDelay = oldDelay
	}()

	srv, rec := startUploadServer(t, func(call int, c capturedUpload) (int, string) {
		switch call {
		case 1:
			return http.StatusOK, `{"code":"0000","data":{"fid":"","wcFileId":""},"msg":"ok"}`
		case 2:
			return http.StatusBadGateway, "bad gateway"
		default:
			return http.StatusOK, `{"code":"0000","data":{"fid":"FID-MULTI","wcFileId":"WC-MULTI"},"msg":"ok"}`
		}
	})
	d := newUploadTestDriver(srv.URL)
	// Serial here so the request order (part 1, failed part 2, retried part 2)
	// and the exact progress values are deterministic; concurrency is covered
	// by the TestUploadConcurrent* tests below.
	d.UploadConcurrency = 1

	var progress []float64
	up := func(p float64) { progress = append(progress, p) }
	req := uploadRequest{dirID: "dir-2", name: "ten.bin", size: 10, spaceType: wopan.SpaceTypePersonal, fileType: "5"}
	err := d.uploadFile(context.Background(), req, func() (io.Reader, error) {
		return bytes.NewReader([]byte("abcdefghij")), nil
	}, up)
	if err != nil {
		t.Fatalf("uploadFile returned error: %v", err)
	}

	reqs := rec.snapshot()
	if len(reqs) != 3 {
		t.Fatalf("got %d upload requests, want 3 (part 1, failed part 2, retried part 2)", len(reqs))
	}
	type wantPart struct {
		index string
		size  string
		data  string
	}
	wants := []wantPart{
		{"1", "4", "abcd"},
		{"2", "6", "efghij"},
		{"2", "6", "efghij"},
	}
	var uniqueID string
	for i, want := range wants {
		fields, _, data := parseCapturedUpload(t, reqs[i])
		if fields["partIndex"] != want.index || fields["partSize"] != want.size || string(data) != want.data {
			t.Errorf("request %d = partIndex %q partSize %q data %q, want %+v",
				i, fields["partIndex"], fields["partSize"], data, want)
		}
		if fields["totalPart"] != "2" {
			t.Errorf("request %d totalPart = %q, want 2", i, fields["totalPart"])
		}
		if i == 0 {
			uniqueID = fields["uniqueId"]
		} else if fields["uniqueId"] != uniqueID {
			t.Errorf("request %d uniqueId = %q, want the same session id %q", i, fields["uniqueId"], uniqueID)
		}
	}
	if len(progress) < 2 || progress[0] != 40 || progress[len(progress)-1] != 100 {
		t.Fatalf("progress = %v, want 40 ... 100", progress)
	}
}

func TestUploadRetriesSystemBusy(t *testing.T) {
	oldDelay := uploadRetryDelay
	uploadRetryDelay = func(int, int64) time.Duration { return time.Millisecond }
	defer func() { uploadRetryDelay = oldDelay }()

	srv, rec := startUploadServer(t, func(call int, c capturedUpload) (int, string) {
		if call == 1 {
			return http.StatusOK, `{"code":"9999","msg":"系统异常"}`
		}
		return http.StatusOK, `{"code":"0000","data":{"fid":"FID-BUSY","wcFileId":"WC-BUSY"},"msg":"ok"}`
	})
	d := newUploadTestDriver(srv.URL)
	req := uploadRequest{dirID: "dir", name: "busy.txt", size: 5, spaceType: wopan.SpaceTypePersonal, fileType: "5"}
	err := d.uploadFile(context.Background(), req, func() (io.Reader, error) {
		return bytes.NewReader([]byte("hello")), nil
	}, nil)
	if err != nil {
		t.Fatalf("uploadFile returned error: %v", err)
	}
	if got := len(rec.snapshot()); got != 2 {
		t.Fatalf("got %d upload requests, want 2", got)
	}
}

func TestUploadDoesNotRetryFatalCode(t *testing.T) {
	oldDelay := uploadRetryDelay
	uploadRetryDelay = func(int, int64) time.Duration { return time.Millisecond }
	defer func() { uploadRetryDelay = oldDelay }()

	srv, rec := startUploadServer(t, func(call int, c capturedUpload) (int, string) {
		return http.StatusOK, `{"code":"2001","msg":"空间不足"}`
	})
	d := newUploadTestDriver(srv.URL)
	req := uploadRequest{dirID: "dir", name: "full.txt", size: 5, spaceType: wopan.SpaceTypePersonal, fileType: "5"}
	err := d.uploadFile(context.Background(), req, func() (io.Reader, error) {
		return bytes.NewReader([]byte("hello")), nil
	}, nil)
	if err == nil {
		t.Fatal("expected an error for code 2001")
	}
	var pe *uploadPartError
	if !errors.As(err, &pe) || pe.code != "2001" {
		t.Fatalf("error = %v, want uploadPartError with code 2001", err)
	}
	if got := len(rec.snapshot()); got != 1 {
		t.Fatalf("got %d upload requests, want 1 (fatal rejection must not retry)", got)
	}
}

func TestUploadRefreshesExpiredAccessTokenAndRestarts(t *testing.T) {
	oldDelay := uploadRetryDelay
	uploadRetryDelay = func(int, int64) time.Duration { return time.Millisecond }
	defer func() { uploadRetryDelay = oldDelay }()

	const oldToken = "0123456789abcdef"
	const newToken = "fedcba9876543210"

	srv, rec := startUploadServer(t, func(call int, c capturedUpload) (int, string) {
		if call == 1 {
			return http.StatusOK, `{"code":"1001","msg":"用户未登录"}`
		}
		return http.StatusOK, `{"code":"0000","data":{"fid":"FID-REFRESH","wcFileId":"WC-REFRESH"},"msg":"ok"}`
	})

	mock := &woPanMock{}
	d := &Wopan{Addition: Addition{AccessToken: oldToken, RefreshToken: "refresh"}}
	newTestClient(d, mock.transport(t))
	d.client.SetUserAgent(wopan.DefaultUA)
	d.client.ZoneURL = srv.URL

	opens := 0
	var progress []float64
	req := uploadRequest{dirID: "dir-r", name: "refresh.txt", size: 5, spaceType: wopan.SpaceTypePersonal, fileType: "5"}
	err := d.uploadFile(context.Background(), req, func() (io.Reader, error) {
		opens++
		return bytes.NewReader([]byte("hello")), nil
	}, func(p float64) { progress = append(progress, p) })
	if err != nil {
		t.Fatalf("uploadFile returned error: %v (calls: %v)", err, mock.calls)
	}
	if !mock.refreshed {
		t.Fatalf("expected the SDK refresh endpoint to be called (calls: %v)", mock.calls)
	}
	if d.AccessToken != newToken {
		t.Fatalf("AccessToken = %q, want %q", d.AccessToken, newToken)
	}
	if opens != 2 {
		t.Fatalf("source opened %d times, want 2 (restart after refresh)", opens)
	}
	reqs := rec.snapshot()
	if len(reqs) != 2 {
		t.Fatalf("got %d upload requests, want 2", len(reqs))
	}
	fields1, _, _ := parseCapturedUpload(t, reqs[0])
	fields2, _, _ := parseCapturedUpload(t, reqs[1])
	if fields1["accessToken"] != oldToken {
		t.Fatalf("first request accessToken = %q, want old token", fields1["accessToken"])
	}
	if fields2["accessToken"] != newToken {
		t.Fatalf("second request accessToken = %q, want new token", fields2["accessToken"])
	}
	if fields1["uniqueId"] == fields2["uniqueId"] {
		t.Fatal("restarted upload must use a new uniqueId")
	}
	info1 := decryptWoHomeParamForTest(t, oldToken, fields1["fileInfo"])
	info2 := decryptWoHomeParamForTest(t, newToken, fields2["fileInfo"])
	if info1["fileName"] != "refresh.txt" || info2["fileName"] != "refresh.txt" {
		t.Fatalf("unexpected fileInfo after refresh: %#v / %#v", info1, info2)
	}
	if len(progress) == 0 || progress[len(progress)-1] != 100 {
		t.Fatalf("progress = %v, want last value 100", progress)
	}
}

func TestUploadEmptyFile(t *testing.T) {
	srv, rec := startUploadServer(t, func(call int, c capturedUpload) (int, string) {
		return http.StatusOK, `{"code":"0000","data":{"fid":"FID-EMPTY","wcFileId":"WC-EMPTY"},"msg":"ok"}`
	})
	d := newUploadTestDriver(srv.URL)
	req := uploadRequest{dirID: "dir", name: "empty.txt", size: 0, spaceType: wopan.SpaceTypePersonal, fileType: "5"}
	var progress []float64
	err := d.uploadFile(context.Background(), req, func() (io.Reader, error) {
		return bytes.NewReader(nil), nil
	}, func(p float64) { progress = append(progress, p) })
	if err != nil {
		t.Fatalf("uploadFile returned error: %v", err)
	}
	reqs := rec.snapshot()
	if len(reqs) != 1 {
		t.Fatalf("got %d upload requests, want 1", len(reqs))
	}
	fields, _, data := parseCapturedUpload(t, reqs[0])
	if fields["totalPart"] != "1" || fields["partSize"] != "0" || len(data) != 0 {
		t.Fatalf("unexpected empty upload: totalPart=%q partSize=%q data=%d", fields["totalPart"], fields["partSize"], len(data))
	}
	if len(progress) == 0 || progress[len(progress)-1] != 100 {
		t.Fatalf("progress = %v, want last value 100", progress)
	}
}

func TestUploadConcurrentPartsOutOfOrder(t *testing.T) {
	oldChunk := uploadChunkSize
	oldDelay := uploadRetryDelay
	uploadChunkSize = 4
	uploadRetryDelay = func(int, int64) time.Duration { return time.Millisecond }
	defer func() {
		uploadChunkSize = oldChunk
		uploadRetryDelay = oldDelay
	}()

	part2Arrived := make(chan struct{})
	var once sync.Once
	srv, rec := startUploadServer(t, func(call int, c capturedUpload) (int, string) {
		fields, _, _, err := parseUploadMultipart(c.header.Get("Content-Type"), c.raw)
		if err != nil {
			return http.StatusBadRequest, err.Error()
		}
		switch fields["partIndex"] {
		case "1":
			// Nothing finishes part 1 until part 2 is already in flight. A
			// serial implementation deadlocks here and fails via the timeout.
			select {
			case <-part2Arrived:
			case <-time.After(2 * time.Second):
				return http.StatusInternalServerError, `{"code":"9999","msg":"part 2 never arrived while part 1 was pending"}`
			}
			// The fid comes from the response that completes the set, which is
			// part 1 here even though part 3 has the highest index.
			return http.StatusOK, `{"code":"0000","data":{"fid":"FID-FROM-PART1","wcFileId":"WC-PART1"},"msg":"ok"}`
		case "2":
			once.Do(func() { close(part2Arrived) })
			return http.StatusOK, `{"code":"0000","data":{"fid":"","wcFileId":""},"msg":"ok"}`
		default:
			return http.StatusOK, `{"code":"0000","data":{"fid":"","wcFileId":""},"msg":"ok"}`
		}
	})
	d := newUploadTestDriver(srv.URL)
	d.UploadConcurrency = 3

	var mu sync.Mutex
	var progress []float64
	up := func(p float64) {
		mu.Lock()
		progress = append(progress, p)
		mu.Unlock()
	}
	req := uploadRequest{dirID: "dir-c", name: "concurrent.bin", size: 12, spaceType: wopan.SpaceTypePersonal, fileType: "5"}
	err := d.uploadFile(context.Background(), req, func() (io.Reader, error) {
		return bytes.NewReader([]byte("abcdefghijkl")), nil
	}, up)
	if err != nil {
		t.Fatalf("uploadFile returned error: %v", err)
	}

	reqs := rec.snapshot()
	if len(reqs) != 3 {
		t.Fatalf("got %d upload requests, want 3", len(reqs))
	}
	wantData := map[string]string{"1": "abcd", "2": "efgh", "3": "ijkl"}
	var uniqueID string
	seen := map[string]bool{}
	for _, c := range reqs {
		fields, _, data := parseCapturedUpload(t, c)
		idx := fields["partIndex"]
		if seen[idx] {
			t.Fatalf("partIndex %s was sent twice", idx)
		}
		seen[idx] = true
		if fields["totalPart"] != "3" {
			t.Errorf("partIndex %s totalPart = %q, want 3", idx, fields["totalPart"])
		}
		if fields["partSize"] != "4" {
			t.Errorf("partIndex %s partSize = %q, want 4", idx, fields["partSize"])
		}
		if got := string(data); got != wantData[idx] {
			t.Errorf("partIndex %s data = %q, want %q", idx, got, wantData[idx])
		}
		if uniqueID == "" {
			uniqueID = fields["uniqueId"]
		} else if fields["uniqueId"] != uniqueID {
			t.Errorf("partIndex %s uniqueId = %q, want the shared session id %q", idx, fields["uniqueId"], uniqueID)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(progress) != 3 {
		t.Fatalf("progress reports = %v, want 3 updates", progress)
	}
	for i := 1; i < len(progress); i++ {
		if progress[i] <= progress[i-1] {
			t.Fatalf("progress = %v, want strictly increasing", progress)
		}
	}
	if progress[len(progress)-1] != 100 {
		t.Fatalf("progress = %v, want last value 100", progress)
	}
}

func TestUploadConcurrentFatalErrorCancelsOtherParts(t *testing.T) {
	oldChunk := uploadChunkSize
	oldDelay := uploadRetryDelay
	uploadChunkSize = 4
	uploadRetryDelay = func(int, int64) time.Duration { return time.Millisecond }
	defer func() {
		uploadChunkSize = oldChunk
		uploadRetryDelay = oldDelay
	}()

	part2Arrived := make(chan struct{})
	var once sync.Once
	srv, rec := startUploadServer(t, func(call int, c capturedUpload) (int, string) {
		fields, _, _, err := parseUploadMultipart(c.header.Get("Content-Type"), c.raw)
		if err != nil {
			return http.StatusBadRequest, err.Error()
		}
		switch fields["partIndex"] {
		case "1":
			select {
			case <-part2Arrived:
			case <-time.After(2 * time.Second):
				return http.StatusInternalServerError, `{"code":"9999","msg":"part 2 never arrived"}`
			}
			return http.StatusOK, `{"code":"2001","msg":"空间不足"}`
		default:
			once.Do(func() { close(part2Arrived) })
			// Hold the request open until the client cancels it, which proves
			// the failing part tears down the rest of the session.
			<-c.ctx.Done()
			return http.StatusInternalServerError, "canceled"
		}
	})
	d := newUploadTestDriver(srv.URL)
	d.UploadConcurrency = 2

	req := uploadRequest{dirID: "dir-f", name: "fatal.bin", size: 12, spaceType: wopan.SpaceTypePersonal, fileType: "5"}
	err := d.uploadFile(context.Background(), req, func() (io.Reader, error) {
		return bytes.NewReader([]byte("abcdefghijkl")), nil
	}, nil)
	if err == nil {
		t.Fatal("expected an error for code 2001")
	}
	var pe *uploadPartError
	if !errors.As(err, &pe) || pe.code != "2001" {
		t.Fatalf("error = %v, want uploadPartError with code 2001", err)
	}
	if got := len(rec.snapshot()); got != 2 {
		t.Fatalf("got %d upload requests, want 2 (the canceled session must not send further parts)", got)
	}
}

func TestUploadConcurrentRefreshesExpiredAccessTokenAndRestarts(t *testing.T) {
	oldChunk := uploadChunkSize
	oldDelay := uploadRetryDelay
	uploadChunkSize = 4
	uploadRetryDelay = func(int, int64) time.Duration { return time.Millisecond }
	defer func() {
		uploadChunkSize = oldChunk
		uploadRetryDelay = oldDelay
	}()

	const oldToken = "0123456789abcdef"
	const newToken = "fedcba9876543210"

	srv, rec := startUploadServer(t, func(call int, c capturedUpload) (int, string) {
		fields, _, _, err := parseUploadMultipart(c.header.Get("Content-Type"), c.raw)
		if err != nil {
			return http.StatusBadRequest, err.Error()
		}
		if fields["accessToken"] != newToken {
			return http.StatusOK, `{"code":"1001","msg":"用户未登录"}`
		}
		return http.StatusOK, `{"code":"0000","data":{"fid":"FID-REFRESH-MULTI","wcFileId":"WC-REFRESH-MULTI"},"msg":"ok"}`
	})

	mock := &woPanMock{}
	d := &Wopan{Addition: Addition{AccessToken: oldToken, RefreshToken: "refresh", UploadConcurrency: 2}}
	newTestClient(d, mock.transport(t))
	d.client.SetUserAgent(wopan.DefaultUA)
	d.client.ZoneURL = srv.URL

	opens := 0
	var progress []float64
	req := uploadRequest{dirID: "dir-r", name: "refresh-multi.bin", size: 12, spaceType: wopan.SpaceTypePersonal, fileType: "5"}
	err := d.uploadFile(context.Background(), req, func() (io.Reader, error) {
		opens++
		return bytes.NewReader([]byte("abcdefghijkl")), nil
	}, func(p float64) { progress = append(progress, p) })
	if err != nil {
		t.Fatalf("uploadFile returned error: %v (calls: %v)", err, mock.calls)
	}
	if !mock.refreshed {
		t.Fatalf("expected the SDK refresh endpoint to be called (calls: %v)", mock.calls)
	}
	if d.AccessToken != newToken {
		t.Fatalf("AccessToken = %q, want %q", d.AccessToken, newToken)
	}
	if opens != 2 {
		t.Fatalf("source opened %d times, want 2 (restart after refresh)", opens)
	}

	sessions := map[string]map[string]string{}
	partData := map[string]map[string]string{}
	for _, c := range rec.snapshot() {
		fields, _, data := parseCapturedUpload(t, c)
		sid := fields["uniqueId"]
		if sessions[sid] == nil {
			sessions[sid] = map[string]string{}
			partData[sid] = map[string]string{}
		}
		sessions[sid][fields["partIndex"]] = fields["accessToken"]
		partData[sid][fields["partIndex"]] = string(data)
	}
	if len(sessions) != 2 {
		t.Fatalf("got %d upload sessions, want 2 (rejected session + restarted session): %#v", len(sessions), sessions)
	}
	var oldSession, newSession string
	for sid, parts := range sessions {
		for _, token := range parts {
			if token == oldToken {
				oldSession = sid
			} else if token == newToken {
				newSession = sid
			}
		}
	}
	if oldSession == "" || newSession == "" || oldSession == newSession {
		t.Fatalf("sessions = %#v, want one old-token session and a different new-token session", sessions)
	}
	for _, idx := range []string{"1", "2", "3"} {
		if token, ok := sessions[newSession][idx]; !ok || token != newToken {
			t.Fatalf("restarted session missing part %s with new token: %#v", idx, sessions[newSession])
		}
	}
	if partData[newSession]["1"] != "abcd" || partData[newSession]["2"] != "efgh" || partData[newSession]["3"] != "ijkl" {
		t.Fatalf("restarted session data = %#v, want abcd/efgh/ijkl", partData[newSession])
	}
	if len(progress) == 0 || progress[len(progress)-1] != 100 {
		t.Fatalf("progress = %v, want last value 100", progress)
	}
}

func TestUploadConcurrencyFallsBackToDefault(t *testing.T) {
	d := &Wopan{}
	if got := d.uploadConcurrency(); got != defaultUploadConcurrency {
		t.Fatalf("uploadConcurrency() with unset option = %d, want %d", got, defaultUploadConcurrency)
	}
	d.UploadConcurrency = 2
	if got := d.uploadConcurrency(); got != 2 {
		t.Fatalf("uploadConcurrency() = %d, want 2", got)
	}
	d.UploadConcurrency = -1
	if got := d.uploadConcurrency(); got != defaultUploadConcurrency {
		t.Fatalf("uploadConcurrency() with negative option = %d, want %d", got, defaultUploadConcurrency)
	}
}

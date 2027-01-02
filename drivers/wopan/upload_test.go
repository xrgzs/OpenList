package template

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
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
		c := capturedUpload{header: r.Header.Clone(), raw: raw, path: r.URL.Path}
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

func parseCapturedUpload(t *testing.T, c capturedUpload) (map[string]string, string, []byte) {
	t.Helper()
	mediaType, params, err := mime.ParseMediaType(c.header.Get("Content-Type"))
	if err != nil {
		t.Fatalf("parse content type %q: %v", c.header.Get("Content-Type"), err)
	}
	if mediaType != "multipart/form-data" {
		t.Fatalf("content type = %q, want multipart/form-data", mediaType)
	}
	mr := multipart.NewReader(bytes.NewReader(c.raw), params["boundary"])
	fields := map[string]string{}
	var fileName string
	var data []byte
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read multipart part: %v", err)
		}
		body, err := io.ReadAll(part)
		if err != nil {
			t.Fatalf("read multipart part %q: %v", part.FormName(), err)
		}
		if part.FormName() == "file" {
			fileName = part.FileName()
			data = body
		} else {
			fields[part.FormName()] = string(body)
		}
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

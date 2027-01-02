package template

// Upload implementation for WoPan's upload2C endpoint.
//
// The SDK pinned by go.mod (wopan-sdk-go v0.1.5) predates several fixes needed
// for reliable uploads:
//   - uniqueId was the raw millisecond timestamp, so concurrent uploads
//     starting in the same millisecond shared one server-side session;
//   - there was no timeout or retry per part, so one stalled or failed request
//     aborted the whole upload;
//   - upload2C is not a dispatcher request, so an expired access token was
//     never refreshed and the encrypted fileInfo stayed bound to the old key;
//   - parts were sent strictly one after another, so the transfer waited for
//     each part to finish before reading the next one.
//
// This file implements the same upload2C protocol with concurrent parts,
// per-part retries, timeouts, token refresh and response validation. Parts of
// one session are posted by upload_concurrency workers sharing one uniqueId;
// the source is still read sequentially. The server assembles out-of-order
// parts by partIndex and returns the fid with whichever part completes the
// set.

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
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/wopan-sdk-go"
	"golang.org/x/sync/errgroup"
)

const (
	uploadSuccessCode     = "0000"
	uploadCodeAuthInvalid = "1001"
	uploadCodeSystemBusy  = "9999"

	uploadMaxAttempts        = 5
	uploadTimeoutPerChunk    = 5 * time.Minute
	uploadMaxResponseBytes   = 1 << 20
	defaultUploadConcurrency = 4

	woHomeCryptoIV   = "wNSOYIB1k1DjY5lA"
	woHomeTimeLayout = "20060102150405"
)

var (
	beijingTime = time.FixedZone("UTC+8", 8*60*60)

	// uploadChunkSize follows the official client's part size. The final part
	// absorbs the remainder and may reach roughly twice this size. It is a
	// variable so tests can shrink it.
	uploadChunkSize = int64(8 * 1024 * 1024)

	// uploadRetryDelay returns how long to wait before the next attempt of a
	// part (attempt is 1-based and counts the attempt that just failed).
	uploadRetryDelay = func(attempt int, partIndex int64) time.Duration {
		delay := 500 * time.Millisecond
		for i := 1; i < attempt && delay < 5*time.Second; i++ {
			delay *= 2
		}
		if delay > 5*time.Second {
			delay = 5 * time.Second
		}
		return delay
	}

	// uploadPartTimeout bounds one POST of a part. A stalled connection that
	// never returns is retried instead of hanging the upload forever. The
	// value scales with the part size: 5 minutes per 8 MiB.
	uploadPartTimeout = func(partSize int64) time.Duration {
		chunks := (partSize + uploadChunkSize - 1) / uploadChunkSize
		if chunks < 1 {
			chunks = 1
		}
		return time.Duration(chunks) * uploadTimeoutPerChunk
	}
)

type uploadRequest struct {
	dirID     string
	name      string
	size      int64
	modTime   time.Time
	spaceType string
	familyID  string
	fileType  string
}

type uploadData struct {
	Fid      string `json:"fid"`
	WcFileID string `json:"wcFileId"`
}

type uploadResponse struct {
	Code string     `json:"code"`
	Msg  string     `json:"msg"`
	Data uploadData `json:"data"`
}

// uploadPartError carries enough context for the retry logic to tell a
// transient failure from a deterministic rejection and from an expired token.
type uploadPartError struct {
	partIndex   int64
	status      int
	code        string
	msg         string
	token       string
	err         error
	retryable   bool
	authInvalid bool
}

func (e *uploadPartError) Error() string {
	prefix := fmt.Sprintf("wopan: upload part %d", e.partIndex)
	switch {
	case e.err != nil:
		return fmt.Sprintf("%s: %v", prefix, e.err)
	case e.code != "":
		return fmt.Sprintf("%s: code %s: %s", prefix, e.code, e.msg)
	case e.status != 0:
		return fmt.Sprintf("%s: http %d: %s", prefix, e.status, e.msg)
	default:
		return prefix + ": unknown upload error"
	}
}

func (e *uploadPartError) Unwrap() error { return e.err }

// uploadFile uploads one file, retrying the whole session once when the server
// rejects the access token. openSrc is called once per session attempt and
// must return a reader positioned at the beginning of the file.
func (d *Wopan) uploadFile(ctx context.Context, req uploadRequest, openSrc func() (io.Reader, error), up driver.UpdateProgress) error {
	for attempt := 0; ; attempt++ {
		err := d.uploadSession(ctx, req, openSrc, up)
		if err == nil {
			return nil
		}
		var pe *uploadPartError
		if !errors.As(err, &pe) || !pe.authInvalid {
			return err
		}
		if attempt >= 1 {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, rerr := d.refreshUploadToken(pe.token); rerr != nil {
			return fmt.Errorf("wopan: refresh access token for upload: %w", rerr)
		}
		if up != nil {
			up(0)
		}
	}
}

// uploadPartPlan describes one part of an upload session.
type uploadPartPlan struct {
	index int64
	size  int64
}

// buildUploadPartPlans splits size into parts the same way the official client
// does: floor division by the chunk size with a minimum of one part, so the
// final part absorbs the remainder and may reach roughly twice the chunk size.
func buildUploadPartPlans(size int64) []uploadPartPlan {
	total := uploadTotalParts(size)
	plans := make([]uploadPartPlan, 0, total)
	var sent int64
	for i := int64(1); i <= total; i++ {
		partSize := uploadChunkSize
		if i == total {
			partSize = size - sent
		}
		plans = append(plans, uploadPartPlan{index: i, size: partSize})
		sent += partSize
	}
	return plans
}

// uploadPartReader hands out the parts of one session in index order while
// uploading them concurrently. Reads stay serialized because the source is a
// single sequential stream; only the POSTs overlap.
type uploadPartReader struct {
	mu     sync.Mutex
	reader io.Reader
	name   string
	plans  []uploadPartPlan
	next   int
}

func (r *uploadPartReader) nextPart() (uploadPartPlan, []byte, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.next >= len(r.plans) {
		return uploadPartPlan{}, nil, false, nil
	}
	plan := r.plans[r.next]
	r.next++
	buf := make([]byte, plan.size)
	if plan.size > 0 {
		if _, err := io.ReadFull(r.reader, buf); err != nil {
			return uploadPartPlan{}, nil, false, fmt.Errorf("wopan: read %q for part %d/%d: %w", r.name, plan.index, len(r.plans), err)
		}
	}
	return plan, buf, true, nil
}

// uploadSessionState collects the outcome of the concurrent workers: the fid
// returned by whichever part completed the set, progress, and the error to
// report when several workers fail at once.
type uploadSessionState struct {
	mu               sync.Mutex
	up               driver.UpdateProgress
	size             int64
	sent             int64
	fid              string
	authErr          *uploadPartError
	deterministicErr *uploadPartError
	otherErr         error
}

func (s *uploadSessionState) setFid(fid string) {
	if fid == "" {
		return
	}
	s.mu.Lock()
	if s.fid == "" {
		s.fid = fid
	}
	s.mu.Unlock()
}

func (s *uploadSessionState) getFid() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fid
}

func (s *uploadSessionState) addProgress(n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent += n
	if s.up == nil {
		return
	}
	if s.size > 0 {
		s.up(100 * float64(s.sent) / float64(s.size))
	} else {
		s.up(100)
	}
}

// noteError remembers the most useful failure when workers are canceled by
// another worker's error: an expired token wins (the session must be retried
// with a refreshed token), then a deterministic rejection, then anything else.
func (s *uploadSessionState) noteError(err error) {
	if err == nil {
		return
	}
	var pe *uploadPartError
	isPart := errors.As(err, &pe)
	s.mu.Lock()
	defer s.mu.Unlock()
	if isPart && pe.authInvalid {
		if s.authErr == nil {
			s.authErr = pe
		}
		return
	}
	if isPart && !pe.retryable {
		if s.deterministicErr == nil {
			s.deterministicErr = pe
		}
		return
	}
	if !isPart && errors.Is(err, context.Canceled) {
		return
	}
	if s.otherErr == nil {
		s.otherErr = err
	}
}

func (s *uploadSessionState) result(waitErr error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.authErr != nil:
		return s.authErr
	case s.deterministicErr != nil:
		return s.deterministicErr
	case s.otherErr != nil:
		return s.otherErr
	default:
		return waitErr
	}
}

// uploadConcurrency returns the configured number of in-flight parts, falling
// back to the default when the option is unset (for example on storages saved
// before the option existed).
func (d *Wopan) uploadConcurrency() int {
	if d.UploadConcurrency < 1 {
		return defaultUploadConcurrency
	}
	return d.UploadConcurrency
}

// uploadSession runs one upload2C session: one uniqueId, one encrypted
// fileInfo, and all parts of the file posted by upload_concurrency workers.
// The source is still read sequentially; the server assembles out-of-order
// parts by partIndex, and the response of whichever part completes the set
// carries the fid - not necessarily the highest partIndex.
func (d *Wopan) uploadSession(ctx context.Context, req uploadRequest, openSrc func() (io.Reader, error), up driver.UpdateProgress) error {
	token := d.currentAccessToken()
	if len(token) < minAccessTokenLen {
		return fmt.Errorf("wopan: access token is too short for upload (%d characters)", len(token))
	}

	uploadURL := strings.TrimSuffix(d.uploadZoneURL(), "/") + "/openapi/client/" + wopan.KeyUpload2C

	fileInfo := map[string]any{
		"spaceType":   req.spaceType,
		"directoryId": req.dirID,
		"batchNo":     time.Now().In(beijingTime).Format(woHomeTimeLayout),
		"fileName":    req.name,
		"fileSize":    req.size,
		"fileType":    req.fileType,
	}
	if req.spaceType == wopan.SpaceTypeFamily {
		fileInfo["familyId"] = req.familyID
	}
	// shootingTime is the only mtime carrier and only takes effect at creation.
	if !req.modTime.IsZero() {
		fileInfo["shootingTime"] = req.modTime.In(beijingTime).Format(woHomeTimeLayout)
	}
	fileInfoEnc, err := encryptWoHomeParam(token, fileInfo)
	if err != nil {
		return fmt.Errorf("wopan: encrypt upload file info: %w", err)
	}

	uniqueID, err := newUploadUniqueID()
	if err != nil {
		return fmt.Errorf("wopan: generate upload session id: %w", err)
	}

	plans := buildUploadPartPlans(req.size)
	totalPart := int64(len(plans))
	fields := map[string]string{
		"uniqueId":    uniqueID,
		"accessToken": token,
		"fileName":    req.name,
		"psToken":     "undefined",
		"fileSize":    strconv.FormatInt(req.size, 10),
		"totalPart":   strconv.FormatInt(totalPart, 10),
		"channel":     wopan.ChannelWoCloud,
		"directoryId": req.dirID,
		"fileInfo":    fileInfoEnc,
	}

	src, err := openSrc()
	if err != nil {
		return fmt.Errorf("wopan: open upload source: %w", err)
	}
	reader := driver.NewLimitedUploadStream(ctx, src)

	concurrency := d.uploadConcurrency()
	if int64(concurrency) > totalPart {
		concurrency = int(totalPart)
	}
	if concurrency < 1 {
		concurrency = 1
	}
	state := &uploadSessionState{up: up, size: req.size}
	parts := &uploadPartReader{reader: reader, name: req.name, plans: plans}

	g, gctx := errgroup.WithContext(ctx)
	for worker := 0; worker < concurrency; worker++ {
		g.Go(func() error {
			for {
				if err := gctx.Err(); err != nil {
					return err
				}
				plan, buf, ok, err := parts.nextPart()
				if err != nil {
					state.noteError(err)
					return err
				}
				if !ok {
					return nil
				}
				// Buffer one part so a failed POST can be re-sent byte for byte
				// without rewinding the source stream.
				data, err := d.uploadPartWithRetry(gctx, uploadURL, fields, buf, req.name, token, plan.index, plan.size, totalPart)
				if err != nil {
					state.noteError(err)
					return err
				}
				state.setFid(data.Fid)
				state.addProgress(plan.size)
			}
		})
	}
	waitErr := g.Wait()
	if waitErr != nil {
		return state.result(waitErr)
	}
	if state.getFid() == "" {
		return fmt.Errorf("wopan: upload %q completed without a fid", req.name)
	}
	return nil
}

// uploadPartWithRetry sends one part, retrying transient failures on the same
// buffered bytes and with the same session/fields.
func (d *Wopan) uploadPartWithRetry(ctx context.Context, uploadURL string, baseFields map[string]string, data []byte, fileName, token string, partIndex, partSize, total int64) (*uploadData, error) {
	// Each part gets its own copy of the session fields: workers post
	// concurrently and must not mutate a shared map.
	fields := make(map[string]string, len(baseFields)+2)
	for k, v := range baseFields {
		fields[k] = v
	}
	fields["partSize"] = strconv.FormatInt(partSize, 10)
	fields["partIndex"] = strconv.FormatInt(partIndex, 10)
	var lastErr *uploadPartError
	for attempt := 1; attempt <= uploadMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		attemptCtx, cancel := context.WithTimeout(ctx, uploadPartTimeout(int64(len(data))))
		result, err := d.uploadPartOnce(attemptCtx, uploadURL, fields, data, fileName)
		cancel()
		if err == nil {
			return result, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var pe *uploadPartError
		if !errors.As(err, &pe) {
			pe = &uploadPartError{err: err, retryable: true}
		}
		pe.partIndex = partIndex
		pe.token = token
		if pe.authInvalid || !pe.retryable {
			return nil, pe
		}
		lastErr = pe
		if attempt == uploadMaxAttempts {
			break
		}
		timer := time.NewTimer(uploadRetryDelay(attempt, partIndex))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, fmt.Errorf("wopan: upload part %d/%d failed after %d attempts: %w", partIndex, total, uploadMaxAttempts, lastErr)
}

func (d *Wopan) uploadPartOnce(ctx context.Context, uploadURL string, fields map[string]string, data []byte, fileName string) (*uploadData, error) {
	boundary, err := randomHex(16)
	if err != nil {
		return nil, &uploadPartError{err: fmt.Errorf("generate boundary: %w", err), retryable: true}
	}
	body, contentType, contentLength, err := buildUploadMultipart(boundary, fields, fileName, data)
	if err != nil {
		return nil, &uploadPartError{err: fmt.Errorf("build multipart body: %w", err)}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, body)
	if err != nil {
		return nil, &uploadPartError{err: err}
	}
	req.ContentLength = contentLength
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Origin", "https://pan.wo.cn")
	req.Header.Set("Referer", "https://pan.wo.cn/")
	req.Header.Set("User-Agent", wopan.DefaultUA)

	resp, err := d.httpClient().Do(req)
	if err != nil {
		return nil, &uploadPartError{err: err, retryable: true}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, uploadMaxResponseBytes))
	if err != nil {
		return nil, &uploadPartError{err: fmt.Errorf("read response: %w", err), retryable: true}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &uploadPartError{
			status:    resp.StatusCode,
			msg:       truncateUploadBody(raw),
			retryable: resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests,
		}
	}
	var out uploadResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &uploadPartError{
			err:       fmt.Errorf("decode response: %w (body %s)", err, truncateUploadBody(raw)),
			retryable: true,
		}
	}
	if out.Code != uploadSuccessCode {
		pe := &uploadPartError{code: out.Code, msg: out.Msg}
		switch out.Code {
		case uploadCodeAuthInvalid:
			pe.authInvalid = true
		case uploadCodeSystemBusy:
			pe.retryable = true
		}
		return nil, pe
	}
	return &out.Data, nil
}

// httpClient returns the HTTP client used for upload traffic. setupClient
// installs a dedicated client; tests may leave it nil to use the default one.
func (d *Wopan) httpClient() *http.Client {
	if d.uploadClient != nil {
		return d.uploadClient
	}
	return http.DefaultClient
}

func newUploadHTTPClient() *http.Client {
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Client{}
	}
	clone := transport.Clone()
	clone.MaxIdleConnsPerHost = 16
	clone.MaxIdleConns = 64
	return &http.Client{Transport: clone}
}

// uploadZoneURL returns the upload endpoint: the manually configured
// upload_zone, the server-assigned zone filled in by InitData, or the SDK's
// default fallback.
func (d *Wopan) uploadZoneURL() string {
	if d.client != nil && d.client.ZoneURL != "" {
		return d.client.ZoneURL
	}
	return wopan.DefaultZoneURL
}

// refreshUploadToken renews the access token after upload2C rejected it. A
// refresh done by another request in the meantime is reused instead of
// rotating the refresh token twice.
func (d *Wopan) refreshUploadToken(failedToken string) (string, error) {
	d.refreshMu.Lock()
	defer d.refreshMu.Unlock()
	if current := d.currentAccessToken(); current != "" && current != failedToken {
		return current, nil
	}
	if d.client == nil {
		return "", errors.New("wopan: client is not initialized")
	}
	if err := d.client.RefreshToken(); err != nil {
		return "", err
	}
	// The SDK callback normally updates the snapshot; fall back to asking the
	// SDK directly in case the callback was replaced.
	if current := d.currentAccessToken(); current == failedToken || current == "" {
		if token, _ := d.client.GetToken(); len(token) >= minAccessTokenLen {
			d.tokenMu.Lock()
			d.accessTokenSnapshot = token
			d.tokenMu.Unlock()
		}
	}
	current := d.currentAccessToken()
	if len(current) < minAccessTokenLen {
		return "", errors.New("wopan: refreshed access token is invalid")
	}
	return current, nil
}

func uploadTotalParts(size int64) int64 {
	if uploadChunkSize <= 0 {
		return 1
	}
	total := size / uploadChunkSize
	if total == 0 {
		total = 1
	}
	return total
}

func buildUploadMultipart(boundary string, fields map[string]string, fileName string, data []byte) (io.Reader, string, int64, error) {
	// Write every field and the opening header of the file part into a small
	// buffer, then stream the file bytes and the closing boundary. This keeps
	// the exact Content-Length without copying the part data a second time.
	var head bytes.Buffer
	mw := multipart.NewWriter(&head)
	if err := mw.SetBoundary(boundary); err != nil {
		return nil, "", 0, err
	}
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			return nil, "", 0, err
		}
	}
	if _, err := mw.CreateFormFile("file", fileName); err != nil {
		return nil, "", 0, err
	}
	tail := "\r\n--" + boundary + "--\r\n"
	total := int64(head.Len()) + int64(len(data)) + int64(len(tail))
	body := io.MultiReader(bytes.NewReader(head.Bytes()), bytes.NewReader(data), strings.NewReader(tail))
	return body, "multipart/form-data; boundary=" + boundary, total, nil
}

// encryptWoHomeParam produces the wohome AES-CBC (PKCS#7, base64) ciphertext
// used by the upload fileInfo field. The key is the first 16 bytes of the
// access token that is sent in the same request.
func encryptWoHomeParam(accessToken string, param map[string]any) (string, error) {
	if len(accessToken) < minAccessTokenLen {
		return "", fmt.Errorf("access token must be at least %d characters", minAccessTokenLen)
	}
	plain, err := json.Marshal(param)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher([]byte(accessToken[:minAccessTokenLen]))
	if err != nil {
		return "", err
	}
	padding := aes.BlockSize - len(plain)%aes.BlockSize
	padded := append(plain, bytes.Repeat([]byte{byte(padding)}, padding)...)
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, []byte(woHomeCryptoIV)).CryptBlocks(out, padded)
	return base64.StdEncoding.EncodeToString(out), nil
}

func newUploadUniqueID() (string, error) {
	suffix, err := randomHex(6)
	if err != nil {
		return "", err
	}
	return strconv.FormatInt(time.Now().UnixMilli(), 10) + "_" + suffix, nil
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func truncateUploadBody(raw []byte) string {
	const limit = 500
	s := strings.TrimSpace(string(raw))
	if len(s) > limit {
		s = s[:limit] + "..."
	}
	return s
}

// rewindUploadStream returns a reader positioned at the start of the stream
// again. It is only needed when an upload has to restart after a token refresh.
func rewindUploadStream(stream model.FileStreamer, size int64) (io.Reader, error) {
	if seeker, ok := stream.(io.Seeker); ok {
		if _, err := seeker.Seek(0, io.SeekStart); err == nil {
			return stream, nil
		}
	}
	if f := stream.GetFile(); f != nil {
		return io.NewSectionReader(f, 0, size), nil
	}
	r, err := stream.RangeRead(http_range.Range{Start: 0, Length: size})
	if err != nil {
		return nil, err
	}
	return r, nil
}

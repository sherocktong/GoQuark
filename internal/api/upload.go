package api

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ButterFuture/GoQuark/internal/client"
)

const (
	uploadPrePath    = "/1/clouddrive/file/upload/pre"
	uploadHashPath   = "/1/clouddrive/file/update/hash"
	uploadAuthPath   = "/1/clouddrive/file/upload/auth"
	uploadFinishPath = "/1/clouddrive/file/upload/finish"
	createFolderPath = "/1/clouddrive/file"

	// The OSS signature covers x-oss-user-agent, so this string must be sent
	// verbatim on parts and on the multipart commit.
	ossUserAgent = "aliyun-sdk-js/1.0.0 Chrome 145.0.0.0 on Windows 10 64-bit"

	defaultPartSize = 4 << 20
	maxParts        = 10000
	uploadAttempts  = 3
)

// ossHTTP is separate from the API client on purpose: OSS must not receive the
// cookie/common query params the API signs, and part uploads need no deadline.
var ossHTTP = &http.Client{Transport: client.NewBrowserTransport(true)}

// UploadOptions controls a single upload.
type UploadOptions struct {
	// Overwrite allows the upload to proceed when the destination name already
	// exists. Quark resolves the clash server-side (keeping both, the new one
	// renamed to "name(1)"), so the default is to refuse.
	Overwrite bool
	// Concurrency is the number of parts uploaded in parallel. 0 uses the
	// value suggested by the server (clamped to 1..8).
	Concurrency int
	// OnProgress, when set, is called after every uploaded part with the
	// number of bytes already transferred and the total file size.
	OnProgress func(uploaded, total int64)
}

// UploadResult describes the file created by UploadFile.
type UploadResult struct {
	FID      string `json:"fid"`
	FileName string `json:"file_name"`
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Rapid    bool   `json:"rapid"`
}

// EnsureDir resolves a remote directory, creating any missing segment, and
// returns its fid.
func EnsureDir(c *client.Client, dir string) (string, error) {
	dir = path.Clean(cleanPath(dir))
	if dir == "/" || dir == "." {
		return "0", nil
	}
	fid, isDir, err := ResolvePath(c, dir)
	if err == nil {
		if !isDir {
			return "", fmt.Errorf("%s is a file, not a directory", dir)
		}
		return fid, nil
	}
	parent := path.Dir(dir)
	pfid, err := EnsureDir(c, parent)
	if err != nil {
		return "", err
	}
	name := path.Base(dir)
	fid, err = createFolder(c, pfid, name)
	if err != nil {
		return "", err
	}
	return fid, nil
}

func createFolder(c *client.Client, pdirFID, name string) (string, error) {
	resp, err := c.DoJSON("POST", client.DriveDomain+createFolderPath, nil, map[string]any{
		"pdir_fid":      pdirFID,
		"file_name":     name,
		"dir_path":      "",
		"dir_init_lock": false,
	})
	if err != nil {
		return "", fmt.Errorf("create folder %s: %w", name, err)
	}
	if err := uploadStatus(resp, "create folder"); err != nil {
		return "", err
	}
	data, _ := resp["data"].(map[string]any)
	fid := str(data["fid"])
	if fid == "" {
		return "", fmt.Errorf("create folder %s: response without fid", name)
	}
	return fid, nil
}

// UploadFile uploads localPath to remotePath.
//
// remotePath is either a directory (trailing "/" or an existing directory) —
// the local base name is kept — or a full destination path whose parent is
// created when missing.
func UploadFile(ctx context.Context, c *client.Client, localPath, remotePath string, opt UploadOptions) (*UploadResult, error) {
	if DemoMode {
		return nil, errors.New("demo mode: upload requires a real session (goquark login)")
	}
	info, err := os.Stat(localPath)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%s is a directory; only single files can be uploaded", localPath)
	}
	if info.Size() == 0 {
		return nil, fmt.Errorf("%s is empty; Quark's multipart upload cannot store 0-byte files", localPath)
	}

	dirFID, destPath, err := resolveUploadTarget(c, remotePath, filepath.Base(localPath))
	if err != nil {
		return nil, err
	}
	fileName := path.Base(destPath)

	entries, err := ListDir(c, dirFID, 1, 200)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.Name == fileName && !opt.Overwrite {
			return nil, fmt.Errorf("%s already exists (pass --overwrite to upload anyway)", destPath)
		}
	}

	file, err := os.Open(localPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	u := &uploader{
		c:        c,
		opts:     opt,
		size:     info.Size(),
		fileName: fileName,
		mime:     mimeType(fileName),
	}
	u.session, err = u.prepare(ctx, dirFID)
	if err != nil {
		return nil, err
	}

	if u.session.alreadyDone {
		u.rapid = true
	} else {
		if err := u.uploadParts(ctx, file); err != nil {
			return nil, err
		}
		finish, err := u.hashAndCommit(ctx)
		if err != nil {
			return nil, err
		}
		u.rapid = finish
	}

	fid, name, size, err := u.finish(ctx)
	if err != nil {
		return nil, err
	}
	if name == "" {
		name = fileName
	}
	if size <= 0 {
		size = info.Size()
	}
	// The drive renames clashing names ("a(1).bin") asynchronously; the listing
	// is the source of truth, not the finish payload.
	if fid != "" {
		if entries, lerr := ListDir(c, dirFID, 1, 200); lerr == nil {
			for _, e := range entries {
				if e.FID == fid {
					name = e.Name
					if e.Size > 0 {
						size = e.Size
					}
					break
				}
			}
		}
	}
	return &UploadResult{
		FID:      fid,
		FileName: name,
		Path:     path.Join(path.Dir(destPath), name),
		Size:     size,
		Rapid:    u.rapid,
	}, nil
}

// resolveUploadTarget decides which directory receives the file and what its
// final remote path will be.
func resolveUploadTarget(c *client.Client, remotePath, localName string) (dirFID, destPath string, err error) {
	remotePath = strings.TrimSpace(remotePath)
	if remotePath == "" {
		remotePath = "/"
	}
	dirIntent := strings.HasSuffix(remotePath, "/")
	clean := path.Clean(cleanPath(remotePath))

	if clean != "/" {
		fid, isDir, rerr := ResolvePath(c, clean)
		switch {
		case rerr == nil && isDir:
			return fid, path.Join(clean, localName), nil
		case rerr == nil && !isDir:
			if dirIntent {
				return "", "", fmt.Errorf("%s is a file, not a directory", clean)
			}
			fid, err := EnsureDir(c, path.Dir(clean))
			if err != nil {
				return "", "", err
			}
			return fid, clean, nil
		}
	}

	if dirIntent {
		fid, err := EnsureDir(c, clean)
		if err != nil {
			return "", "", err
		}
		return fid, path.Join(clean, localName), nil
	}

	parent := path.Dir(clean)
	name := path.Base(clean)
	if name == "." || name == "/" || name == "" {
		name = localName
	}
	fid, err := EnsureDir(c, parent)
	if err != nil {
		return "", "", err
	}
	return fid, path.Join(parent, name), nil
}

func mimeType(name string) string {
	if m := mime.TypeByExtension(filepath.Ext(name)); m != "" {
		return m
	}
	return "application/octet-stream"
}

// uploadSession is the state returned by the upload/pre call.
type uploadSession struct {
	taskID     string
	bucket     string
	objKey     string
	uploadID   string
	uploadURL  string
	authInfo   any
	callback   any
	partSize   int64
	partThread int

	alreadyDone bool
}

type uploader struct {
	c        *client.Client
	opts     UploadOptions
	size     int64
	fileName string
	mime     string
	session  *uploadSession
	rapid    bool

	etags      []string
	totalParts int
	md5Sum     string
	sha1Sum    string
}

func (u *uploader) prepare(ctx context.Context, dirFID string) (*uploadSession, error) {
	now := time.Now().UnixMilli()
	resp, err := u.call(ctx, uploadPrePath, map[string]any{
		"ccp_hash_update": true,
		"parallel_upload": true,
		"dir_name":        "",
		"file_name":       u.fileName,
		"format_type":     u.mime,
		"l_created_at":    now,
		"l_updated_at":    now,
		"pdir_fid":        dirFID,
		"size":            u.size,
	})
	if err != nil {
		return nil, err
	}
	data, _ := resp["data"].(map[string]any)
	meta, _ := resp["metadata"].(map[string]any)

	s := &uploadSession{
		taskID:     str(data["task_id"]),
		bucket:     str(data["bucket"]),
		objKey:     str(data["obj_key"]),
		uploadID:   str(data["upload_id"]),
		uploadURL:  str(data["upload_url"]),
		authInfo:   data["auth_info"],
		callback:   data["callback"],
		partSize:   i64(meta["part_size"]),
		partThread: int(i64(meta["part_thread"])),
	}
	finish, _ := data["finish"].(bool)
	if finish && str(data["fid"]) != "" {
		s.alreadyDone = true
		return s, nil
	}
	if s.taskID == "" || s.bucket == "" || s.objKey == "" || s.uploadID == "" || s.uploadURL == "" {
		return nil, fmt.Errorf("upload/pre returned an incomplete session: %v", data)
	}
	if s.partSize <= 0 {
		s.partSize = defaultPartSize
	}
	if parts := (u.size + s.partSize - 1) / s.partSize; parts > maxParts {
		s.partSize = (u.size + maxParts - 1) / maxParts
	}
	return s, nil
}

// uploadParts streams the file once, hashing it and pushing parts through a
// bounded worker pool. X-Oss-Hash-Ctx for part N is the SHA-1 state after part
// N-1, so the digest is advanced in the reader goroutine, never in a worker.
func (u *uploader) uploadParts(ctx context.Context, file *os.File) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	partSize := u.session.partSize
	totalParts := int((u.size + partSize - 1) / partSize)
	workers := u.opts.Concurrency
	if workers <= 0 {
		workers = u.session.partThread
	}
	if workers > totalParts {
		workers = totalParts
	}
	if workers > 8 {
		workers = 8
	}
	if workers < 1 {
		workers = 1
	}

	etags := make([]string, totalParts+1)
	md5Hash := md5.New()
	sha1Hash := sha1.New()

	var (
		mu       sync.Mutex
		firstErr error
	)
	fail := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		mu.Unlock()
	}

	jobs := make(chan partJob, workers)
	var wg sync.WaitGroup
	var uploaded int64
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				etag, err := u.putPart(ctx, job.number, job.data, job.hashCtx)
				if err != nil {
					fail(err)
					continue
				}
				mu.Lock()
				etags[job.number] = etag
				mu.Unlock()
				done := atomic.AddInt64(&uploaded, int64(len(job.data)))
				if u.opts.OnProgress != nil {
					u.opts.OnProgress(done, u.size)
				}
			}
		}()
	}

	buf := make([]byte, partSize)
	var readErr error
	for number := 1; number <= totalParts; number++ {
		n, err := io.ReadFull(file, buf)
		if n == 0 {
			readErr = err
			totalParts = number - 1
			break
		}
		chunk := make([]byte, n)
		copy(chunk, buf[:n])
		md5Hash.Write(chunk)
		var hc *ossHashCtx
		if number >= 2 {
			hc, err = sha1Ctx(sha1Hash)
			if err != nil {
				close(jobs)
				wg.Wait()
				return err
			}
		}
		sha1Hash.Write(chunk)
		select {
		case jobs <- partJob{number: number, data: chunk, hashCtx: hc}:
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return u.abortErr(ctx, firstErr)
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			continue
		}
		if err != nil {
			readErr = err
			break
		}
	}
	close(jobs)
	wg.Wait()

	if err := u.abortErr(ctx, firstErr); err != nil {
		return err
	}
	if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
		return fmt.Errorf("read %s: %w", file.Name(), readErr)
	}

	u.etags = etags
	u.totalParts = totalParts
	u.md5Sum = hex.EncodeToString(md5Hash.Sum(nil))
	u.sha1Sum = hex.EncodeToString(sha1Hash.Sum(nil))
	return nil
}

// abortErr prefers a real upload error over the cancellation it caused.
func (u *uploader) abortErr(ctx context.Context, firstErr error) error {
	if firstErr != nil {
		return firstErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

type partJob struct {
	number  int
	data    []byte
	hashCtx *ossHashCtx
}

type ossHashCtx struct {
	HashType string `json:"hash_type"`
	H0       string `json:"h0"`
	H1       string `json:"h1"`
	H2       string `json:"h2"`
	H3       string `json:"h3"`
	H4       string `json:"h4"`
	Nl       string `json:"Nl"`
	Nh       string `json:"Nh"`
	Data     string `json:"data"`
	Num      string `json:"num"`
}

// sha1Ctx snapshots the SHA-1 internal state after everything hashed so far.
func sha1Ctx(h hash.Hash) (*ossHashCtx, error) {
	m, ok := h.(interface{ MarshalBinary() ([]byte, error) })
	if !ok {
		return nil, errors.New("sha1 state is not marshalable")
	}
	state, err := m.MarshalBinary()
	if err != nil {
		return nil, err
	}
	// Go marshals magic(4) + h0..h4 + pending block + processed bytes.
	if len(state) < 32 {
		return nil, fmt.Errorf("unexpected sha1 state length %d", len(state))
	}
	words := state[4:24]
	processed := binary.BigEndian.Uint64(state[len(state)-8:])
	bits := processed * 8
	return &ossHashCtx{
		HashType: "sha1",
		H0:       strconv.FormatUint(uint64(binary.BigEndian.Uint32(words[0:4])), 10),
		H1:       strconv.FormatUint(uint64(binary.BigEndian.Uint32(words[4:8])), 10),
		H2:       strconv.FormatUint(uint64(binary.BigEndian.Uint32(words[8:12])), 10),
		H3:       strconv.FormatUint(uint64(binary.BigEndian.Uint32(words[12:16])), 10),
		H4:       strconv.FormatUint(uint64(binary.BigEndian.Uint32(words[16:20])), 10),
		Nl:       strconv.FormatUint(bits&0xFFFFFFFF, 10),
		Nh:       strconv.FormatUint(bits>>32, 10),
		Data:     "",
		Num:      "0",
	}, nil
}

func (u *uploader) ossObjectURL() string {
	base := u.session.uploadURL
	if i := strings.Index(base, "://"); i >= 0 {
		base = base[i+3:]
	}
	base = strings.TrimSuffix(base, "/")
	return fmt.Sprintf("https://%s.%s/%s", u.session.bucket, base, strings.TrimPrefix(u.session.objKey, "/"))
}

func (u *uploader) hashCtxBase64(hc *ossHashCtx) (string, error) {
	b, err := json.Marshal(hc)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// authKey exchanges the OSS auth metadata for a signature.
func (u *uploader) authKey(ctx context.Context, authMeta string) (string, error) {
	resp, err := u.call(ctx, uploadAuthPath, map[string]any{
		"auth_info": u.session.authInfo,
		"auth_meta": authMeta,
		"task_id":   u.session.taskID,
	})
	if err != nil {
		return "", err
	}
	data, _ := resp["data"].(map[string]any)
	key := str(data["auth_key"])
	if key == "" {
		return "", errors.New("upload/auth returned no auth_key")
	}
	return key, nil
}

// putPart uploads one part, retrying transient failures.
func (u *uploader) putPart(ctx context.Context, number int, data []byte, hc *ossHashCtx) (string, error) {
	var lastErr error
	for attempt := 0; attempt < uploadAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}
		etag, retryable, err := u.putPartOnce(ctx, number, data, hc)
		if err == nil {
			return etag, nil
		}
		lastErr = err
		if !retryable {
			break
		}
	}
	return "", lastErr
}

func (u *uploader) putPartOnce(ctx context.Context, number int, data []byte, hc *ossHashCtx) (etag string, retryable bool, err error) {
	date := httpDate()
	var hashHeader string
	if hc != nil {
		if hashHeader, err = u.hashCtxBase64(hc); err != nil {
			return "", false, err
		}
	}
	authMeta := "PUT\n\n" + u.mime + "\n" + date + "\n"
	if hashHeader != "" {
		authMeta += "X-Oss-Hash-Ctx:" + hashHeader + "\n"
	}
	authMeta += "x-oss-date:" + date + "\n" +
		"x-oss-user-agent:" + ossUserAgent + "\n" +
		fmt.Sprintf("/%s/%s?partNumber=%d&uploadId=%s", u.session.bucket, u.session.objKey, number, u.session.uploadID)

	authKey, err := u.authKey(ctx, authMeta)
	if err != nil {
		return "", false, err
	}

	rawURL := fmt.Sprintf("%s?partNumber=%d&uploadId=%s", u.ossObjectURL(), number, url.QueryEscape(u.session.uploadID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, rawURL, bytes.NewReader(data))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Authorization", authKey)
	req.Header.Set("Content-Type", u.mime)
	req.Header.Set("x-oss-date", date)
	req.Header.Set("x-oss-user-agent", ossUserAgent)
	if hashHeader != "" {
		req.Header.Set("X-Oss-Hash-Ctx", hashHeader)
	}

	resp, err := ossHTTP.Do(req)
	if err != nil {
		return "", true, fmt.Errorf("upload part %d: %w", number, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))

	if resp.StatusCode == http.StatusConflict && bytes.Contains(body, []byte("PartAlreadyExist")) {
		// A retried part was already stored; reuse the ETag from the error.
		var ossErr struct {
			Code     string `xml:"Code"`
			PartEtag string `xml:"PartEtag"`
		}
		if xml.Unmarshal(body, &ossErr) == nil && ossErr.PartEtag != "" {
			return ossErr.PartEtag, false, nil
		}
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		etag = resp.Header.Get("ETag")
		if etag == "" {
			return "", false, fmt.Errorf("upload part %d: empty ETag", number)
		}
		return etag, false, nil
	}
	err = fmt.Errorf("upload part %d: HTTP %d: %s", number, resp.StatusCode, strings.TrimSpace(string(body)))
	return "", resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests, err
}

type completeMultipartUpload struct {
	XMLName xml.Name       `xml:"CompleteMultipartUpload"`
	Parts   []completePart `xml:"Part"`
}

type completePart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

// hashAndCommit registers the digests, then completes the multipart upload
// unless the server recognised the file and finished it instantly.
func (u *uploader) hashAndCommit(ctx context.Context) (rapid bool, err error) {
	resp, err := u.call(ctx, uploadHashPath, map[string]any{
		"md5":     u.md5Sum,
		"sha1":    u.sha1Sum,
		"task_id": u.session.taskID,
	})
	if err != nil {
		return false, err
	}
	data, _ := resp["data"].(map[string]any)
	if finish, _ := data["finish"].(bool); finish {
		return true, nil
	}
	if err := u.commit(ctx); err != nil {
		return false, err
	}
	return false, nil
}

func (u *uploader) commit(ctx context.Context) error {
	parts := make([]completePart, 0, u.totalParts)
	for number := 1; number <= u.totalParts; number++ {
		parts = append(parts, completePart{PartNumber: number, ETag: u.etags[number]})
	}
	body, err := xml.Marshal(completeMultipartUpload{Parts: parts})
	if err != nil {
		return err
	}
	sum := md5.Sum(body)
	contentMD5 := base64.StdEncoding.EncodeToString(sum[:])

	callback := ""
	if u.session.callback != nil {
		raw, err := json.Marshal(u.session.callback)
		if err != nil {
			return fmt.Errorf("encode callback: %w", err)
		}
		callback = base64.StdEncoding.EncodeToString(raw)
	}

	date := httpDate()
	authMeta := "POST\n" + contentMD5 + "\napplication/xml\n" + date + "\n" +
		"x-oss-callback:" + callback + "\n" +
		"x-oss-date:" + date + "\n" +
		"x-oss-user-agent:" + ossUserAgent + "\n" +
		fmt.Sprintf("/%s/%s?uploadId=%s", u.session.bucket, u.session.objKey, u.session.uploadID)
	authKey, err := u.authKey(ctx, authMeta)
	if err != nil {
		return err
	}

	rawURL := u.ossObjectURL() + "?uploadId=" + url.QueryEscape(u.session.uploadID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", authKey)
	req.Header.Set("Content-MD5", contentMD5)
	req.Header.Set("Content-Type", "application/xml")
	req.Header.Set("Referer", client.PanDomain+"/")
	req.Header.Set("x-oss-callback", callback)
	req.Header.Set("x-oss-date", date)
	req.Header.Set("x-oss-user-agent", ossUserAgent)

	resp, err := ossHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("complete upload: %w", err)
	}
	defer resp.Body.Close()
	body, _ = io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("complete upload: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// finish tells the drive the upload is complete and returns the new entry.
func (u *uploader) finish(ctx context.Context) (fid, name string, size int64, err error) {
	resp, err := u.call(ctx, uploadFinishPath, map[string]any{
		"obj_key": u.session.objKey,
		"task_id": u.session.taskID,
	})
	if err != nil {
		return "", "", 0, err
	}
	data, _ := resp["data"].(map[string]any)
	return str(data["fid"]), str(data["file_name"]), i64(data["size"]), nil
}

func (u *uploader) call(ctx context.Context, apiPath string, body map[string]any) (map[string]any, error) {
	resp, err := u.c.DoJSONCtx(ctx, "POST", client.DriveDomain+apiPath, nil, body)
	if err != nil {
		return nil, err
	}
	if err := uploadStatus(resp, apiPath); err != nil {
		return nil, err
	}
	return resp, nil
}

func uploadStatus(resp map[string]any, what string) error {
	code := i64(resp["code"])
	status := i64(resp["status"])
	if code == 0 && (status == 0 || status == 200) {
		return nil
	}
	msg := str(resp["message"])
	if msg == "" {
		msg = fmt.Sprintf("code=%d status=%d", code, status)
	}
	return fmt.Errorf("%s failed: %s", what, msg)
}

func httpDate() string { return time.Now().UTC().Format(http.TimeFormat) }

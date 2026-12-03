package baidu

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"omni-dav/internal/provider"
)

const maxPrecreateRounds = 3

// Init 在驱动启动阶段按配置或 uinfo vip_type 确定上传分片大小，避免首个大文件上传时才暴露账号权限异常。
func (p *Provider) Init(ctx context.Context) error {
	_, err := p.ensurePartSize(ctx)
	return err
}

func (p *Provider) ensurePartSize(ctx context.Context) (int64, error) {
	p.partMu.Lock()
	if p.partSize > 0 {
		sz := p.partSize
		p.partMu.Unlock()
		return sz, nil
	}
	if p.client.cfg.PartSizeMB > 0 {
		sz := int64(p.client.cfg.PartSizeMB) * 1024 * 1024
		p.partSize = sz
		p.partMu.Unlock()
		return sz, nil
	}
	p.partMu.Unlock()

	uinfo, err := p.client.fetchUInfo(ctx)
	if err != nil {
		return 0, fmt.Errorf("baidu init uinfo: %w", err)
	}
	sz, err := p.applyVIPPartSize(uinfo.VIPType)
	if err != nil {
		return 0, err
	}
	p.client.log.Info("baidu uinfo initialized upload part size",
		slog.Int("vip_type", uinfo.VIPType),
		slog.Int64("part_size_bytes", sz))
	return sz, nil
}

func (p *Provider) applyVIPPartSize(vipType int) (int64, error) {
	var sz int64
	switch vipType {
	case 0:
		sz = PartSizeNormal
	case 1:
		sz = PartSizeVIP
	case 2:
		sz = PartSizeSVIP
	default:
		if vipType < 0 {
			return 0, fmt.Errorf("baidu: invalid vip_type %d from uinfo", vipType)
		}
		p.client.log.Warn("baidu unexpected vip_type, using 32MB slice size", "vip_type", vipType)
		sz = PartSizeSVIP
	}

	p.partMu.Lock()
	defer p.partMu.Unlock()
	if p.client.cfg.PartSizeMB > 0 {
		p.partSize = int64(p.client.cfg.PartSizeMB) * 1024 * 1024
	} else if p.partSize == 0 {
		p.partSize = sz
	}
	return p.partSize, nil
}

// Put 将输入流按百度三段式协议（precreate -> locateupload/superfile2 -> create）流式分片上传并覆盖同名文件。
// 空文件直接返回 ErrBaiduEmptyFilesNotAllowed；未知长度流会落盘到有界临时文件后分片并发上传，内存始终保持 O(1) 级别。
func (p *Provider) Put(
	ctx context.Context,
	relPath string,
	r io.Reader,
	size int64,
	mtime time.Time,
) (*provider.Entry, error) {
	if ctx == nil {
		return nil, errors.New("baidu: context is required")
	}
	if r == nil {
		return nil, errors.New("baidu: upload reader is nil")
	}
	if size == 0 {
		p.client.log.Warn("baidu rejected empty file upload", "path", relPath)
		return nil, ErrBaiduEmptyFilesNotAllowed
	}

	cleanRel := cleanRelPath(relPath)
	if cleanRel == "/" {
		return nil, errors.New("baidu: cannot upload to root path")
	}
	remotePath := p.toBaiduPath(cleanRel)

	partSize, err := p.ensurePartSize(ctx)
	if err != nil {
		return nil, err
	}

	src, err := p.prepareUploadSource(r, size, partSize)
	if err != nil {
		return nil, err
	}
	defer src.close()

	ts := p.client.now().Unix()
	if !mtime.IsZero() {
		ts = mtime.Unix()
	}

	return p.executeUploadFlow(ctx, cleanRel, remotePath, src, partSize, ts)
}

func (p *Provider) executeUploadFlow(
	ctx context.Context,
	cleanRel string,
	remotePath string,
	src *uploadSource,
	partSize int64,
	ts int64,
) (*provider.Entry, error) {
	for round := 0; round < maxPrecreateRounds; round++ {
		preResp, err := p.precreate(ctx, remotePath, src, ts)
		if err != nil {
			return nil, err
		}
		if preResp.ReturnType == 2 {
			p.client.log.Info("baidu rapid upload hit", "path", cleanRel, "size", src.size)
			return entryFromPrecreate(cleanRel, preResp, src, ts), nil
		}
		if preResp.UploadID == "" {
			return nil, errors.New("baidu: precreate returned empty uploadid")
		}

		partIndices, err := resolveUploadIndices(preResp.BlockList, len(src.blockList))
		if err != nil {
			return nil, err
		}

		uploadBase := p.locateUploadServer(ctx, remotePath, preResp.UploadID)
		err = p.uploadParts(ctx, uploadBase, remotePath, preResp.UploadID, src, partSize, partIndices)
		if err != nil {
			if errors.Is(err, ErrBaiduUploadIDExpired) && round < maxPrecreateRounds-1 {
				p.client.log.Warn("baidu uploadid invalid or expired, re-running precreate",
					"path", cleanRel, "round", round+1, "error", err)
				continue
			}
			return nil, err
		}

		createResp, err := p.createFile(ctx, remotePath, preResp.UploadID, src, ts)
		if err != nil {
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.IsUploadIDExpired() && round < maxPrecreateRounds-1 {
				p.client.log.Warn("baidu uploadid expired at create stage, re-running precreate",
					"path", cleanRel, "round", round+1, "error", err)
				continue
			}
			return nil, err
		}

		return entryFromCreate(cleanRel, createResp, src, ts), nil
	}
	return nil, fmt.Errorf("baidu: upload %s failed after %d precreate attempts", cleanRel, maxPrecreateRounds)
}

type uploadSource struct {
	ra         io.ReaderAt
	baseOffset int64
	size       int64
	contentMD5 string
	sliceMD5   string
	blockList  []string
	cleanup    func()
}

func (s *uploadSource) close() {
	if s != nil && s.cleanup != nil {
		s.cleanup()
	}
}

func (p *Provider) prepareUploadSource(r io.Reader, declaredSize, partSize int64) (*uploadSource, error) {
	ra, isRA := r.(io.ReaderAt)
	seeker, isSeeker := r.(io.Seeker)
	if isRA && isSeeker {
		return hashSeekableSource(ra, seeker, declaredSize, partSize)
	}
	return spoolStreamSource(r, declaredSize, partSize)
}

// hashSeekableSource 对 *os.File 等支持随机读取和寻址的输入源直接按段流式计算校验值，无需二次落盘。
func hashSeekableSource(ra io.ReaderAt, seeker io.Seeker, declaredSize, partSize int64) (*uploadSource, error) {
	cur, err := seeker.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, fmt.Errorf("baidu: seek current position: %w", err)
	}
	end, err := seeker.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, fmt.Errorf("baidu: seek end position: %w", err)
	}
	if _, err := seeker.Seek(cur, io.SeekStart); err != nil {
		return nil, fmt.Errorf("baidu: restore seek position: %w", err)
	}

	avail := end - cur
	if avail == 0 {
		return nil, ErrBaiduEmptyFilesNotAllowed
	}
	actualSize := avail
	if declaredSize > 0 {
		if avail < declaredSize {
			return nil, fmt.Errorf("baidu: upload source shorter than declared size (%d < %d)", avail, declaredSize)
		}
		actualSize = declaredSize
	}

	sr := io.NewSectionReader(ra, cur, actualSize)
	total, fullMD5, sliceMD5, blocks, err := computeStreamHashes(sr, nil, partSize)
	if err != nil {
		return nil, err
	}
	return &uploadSource{
		ra:         ra,
		baseOffset: cur,
		size:       total,
		contentMD5: fullMD5,
		sliceMD5:   sliceMD5,
		blockList:  blocks,
	}, nil
}

// spoolStreamSource 将纯管道流（如 插件实时加密输出）以固定 256KB 缓冲边算 MD5 边落入临时文件，上传结束立即清理。
// 之所以需要落地临时文件，是因为百度 precreate 必须在发送任何分片前提交完整 size、content-md5 与全部 block_list，
// 且 uploadid 过期时必须能从分片 0 重传；该方式同时确保进程内存始终维持在 O(256KB) 而不 OOM。
func spoolStreamSource(r io.Reader, declaredSize, partSize int64) (*uploadSource, error) {
	tmp, err := os.CreateTemp("", "omni-dav-baidu-upload-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("baidu: create upload spool file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}

	reader := r
	if declaredSize > 0 {
		reader = io.LimitReader(r, declaredSize+1)
	}
	total, fullMD5, sliceMD5, blocks, err := computeStreamHashes(reader, tmp, partSize)
	if err != nil {
		cleanup()
		return nil, err
	}
	if declaredSize > 0 && total != declaredSize {
		cleanup()
		return nil, fmt.Errorf("baidu: stream upload size mismatch (declared %d, got %d)", declaredSize, total)
	}

	return &uploadSource{
		ra:         tmp,
		baseOffset: 0,
		size:       total,
		contentMD5: fullMD5,
		sliceMD5:   sliceMD5,
		blockList:  blocks,
		cleanup:    cleanup,
	}, nil
}

func computeStreamHashes(r io.Reader, dst io.Writer, partSize int64) (int64, string, string, []string, error) {
	fullHash := md5.New()
	sliceHash := md5.New()
	partHash := md5.New()

	var total int64
	var partWritten int64
	var blocks []string

	buf := make([]byte, SliceMD5Size)
	for {
		n, readErr := r.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if dst != nil {
				if _, wErr := dst.Write(chunk); wErr != nil {
					return 0, "", "", nil, fmt.Errorf("baidu: write spool file: %w", wErr)
				}
			}
			if total < SliceMD5Size {
				rem := SliceMD5Size - total
				take := int64(n)
				if take > rem {
					take = rem
				}
				_, _ = sliceHash.Write(chunk[:take])
			}
			_, _ = fullHash.Write(chunk)

			// 单次 Read 可能跨越 partSize 边界，按分片剩余空间逐段切分以保证 block_list 严格对齐。
			off := 0
			for off < n {
				space := partSize - partWritten
				step := n - off
				if int64(step) > space {
					step = int(space)
				}
				_, _ = partHash.Write(chunk[off : off+step])
				partWritten += int64(step)
				off += step
				if partWritten == partSize {
					partSum := partHash.Sum(nil)
					partMD5 := hex.EncodeToString(partSum)
					blocks = append(blocks, partMD5)
					partHash.Reset()
					partWritten = 0
				}
			}
			total += int64(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return 0, "", "", nil, fmt.Errorf("baidu: read upload stream: %w", readErr)
		}
	}

	if total == 0 {
		return 0, "", "", nil, ErrBaiduEmptyFilesNotAllowed
	}
	if partWritten > 0 {
		tailSum := partHash.Sum(nil)
		tailMD5 := hex.EncodeToString(tailSum)
		blocks = append(blocks, tailMD5)
	}
	fullSum := fullHash.Sum(nil)
	fullMD5 := hex.EncodeToString(fullSum)
	sliceSum := sliceHash.Sum(nil)
	sliceMD5 := hex.EncodeToString(sliceSum)
	return total, fullMD5, sliceMD5, blocks, nil
}

func (p *Provider) precreate(ctx context.Context, remotePath string, src *uploadSource, ts int64) (*PrecreateResp, error) {
	blockJSON, err := json.Marshal(src.blockList)
	if err != nil {
		return nil, fmt.Errorf("baidu: encode block_list: %w", err)
	}

	q := url.Values{}
	q.Set("method", "precreate")

	form := url.Values{}
	form.Set("path", remotePath)
	form.Set("size", strconv.FormatInt(src.size, 10))
	form.Set("isdir", "0")
	form.Set("autoinit", "1")
	form.Set("rtype", "3")
	form.Set("block_list", string(blockJSON))
	form.Set("content-md5", src.contentMD5)
	form.Set("slice-md5", src.sliceMD5)
	form.Set("local_ctime", strconv.FormatInt(ts, 10))
	form.Set("local_mtime", strconv.FormatInt(ts, 10))

	var resp PrecreateResp
	if err := p.client.doAPI(ctx, http.MethodPost, "/rest/2.0/xpan/file", q, form, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// locateUploadServer 向 PCS 上传域（uploadBase，默认 d.pcs.baidu.com）协商最优上传节点；
// 不能请求 pan.baidu.com 主域以免命中非 PCS 路由返回异常报文，失败时显式告警并回退至 uploadBase。
func (p *Provider) locateUploadServer(ctx context.Context, remotePath, uploadID string) string {
	q := url.Values{}
	q.Set("method", "locateupload")
	q.Set("appid", DefaultUploadAppID)
	q.Set("path", remotePath)
	q.Set("uploadid", uploadID)
	q.Set("upload_version", "2.0")

	uploadBase := p.client.uploadBase
	if uploadBase == "" {
		uploadBase = DefaultUploadBase
	}

	var resp LocateUploadResp
	err := p.client.doAPIAt(ctx, uploadBase, http.MethodGet, "/rest/2.0/pcs/file", q, nil, &resp)
	if err == nil {
		if chosen := pickLocateServer(&resp); chosen != "" {
			return chosen
		}
		err = errors.New("locateupload returned no usable servers")
	}

	p.client.log.Warn("baidu locateupload unavailable, using backup upload domain",
		"path", remotePath,
		"fallback", uploadBase,
		"reason", err)
	return uploadBase
}

func pickLocateServer(resp *LocateUploadResp) string {
	if resp == nil {
		return ""
	}
	for _, s := range resp.Servers {
		if norm := normalizeUploadURL(s.Server); norm != "" {
			return norm
		}
	}
	for _, s := range resp.Server {
		if norm := normalizeUploadURL(s); norm != "" {
			return norm
		}
	}
	if norm := normalizeUploadURL(resp.Host); norm != "" {
		return norm
	}
	for _, s := range resp.BakServer {
		if norm := normalizeUploadURL(s); norm != "" {
			return norm
		}
	}
	return ""
}

func normalizeUploadURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if !strings.HasPrefix(trimmed, "http://") && !strings.HasPrefix(trimmed, "https://") {
		trimmed = "https://" + trimmed
	}
	return strings.TrimRight(trimmed, "/")
}

func resolveUploadIndices(serverList []int, totalBlocks int) ([]int, error) {
	if len(serverList) == 0 {
		indices := make([]int, totalBlocks)
		for i := 0; i < totalBlocks; i++ {
			indices[i] = i
		}
		return indices, nil
	}
	for _, idx := range serverList {
		if idx < 0 || idx >= totalBlocks {
			return nil, fmt.Errorf("baidu: precreate returned invalid block index %d (total=%d)", idx, totalBlocks)
		}
	}
	return serverList, nil
}

func (p *Provider) uploadParts(
	ctx context.Context,
	uploadBase string,
	remotePath string,
	uploadID string,
	src *uploadSource,
	partSize int64,
	indices []int,
) error {
	threads := p.client.cfg.UploadThread
	if threads <= 0 {
		threads = 1
	}

	eg, gctx := errgroup.WithContext(ctx)
	eg.SetLimit(threads)

	for _, partSeq := range indices {
		seq := partSeq
		eg.Go(func() error {
			return p.uploadSinglePart(gctx, uploadBase, remotePath, uploadID, src, partSize, seq)
		})
	}
	return eg.Wait()
}

func (p *Provider) uploadSinglePart(
	ctx context.Context,
	uploadBase string,
	remotePath string,
	uploadID string,
	src *uploadSource,
	partSize int64,
	partSeq int,
) error {
	partStart := int64(partSeq) * partSize
	partLen := partSize
	if rem := src.size - partStart; rem < partLen {
		partLen = rem
	}
	if partLen <= 0 {
		return fmt.Errorf("baidu: invalid part length %d for part %d", partLen, partSeq)
	}

	q := url.Values{}
	q.Set("method", "upload")
	q.Set("type", "tmpfile")
	q.Set("path", remotePath)
	q.Set("uploadid", uploadID)
	q.Set("partseq", strconv.Itoa(partSeq))

	fileName := path.Base(remotePath)
	buildBody := func() (io.Reader, int64, string, error) {
		// 使用 head + SectionReader + tail 三段 MultiReader 流式拼接 multipart 报文，
		// 既能提前算出精确 Content-Length，又无需额外的 io.Pipe 后台协程或大块内存缓冲。
		var head bytes.Buffer
		mw := multipart.NewWriter(&head)
		if _, err := mw.CreateFormFile("file", fileName); err != nil {
			return nil, 0, "", fmt.Errorf("baidu: build multipart header: %w", err)
		}
		boundary := mw.Boundary()
		tail := []byte("\r\n--" + boundary + "--\r\n")

		sr := io.NewSectionReader(src.ra, src.baseOffset+partStart, partLen)
		headR := bytes.NewReader(head.Bytes())
		tailR := bytes.NewReader(tail)
		reader := io.MultiReader(headR, sr, tailR)
		headLen := int64(head.Len())
		tailLen := int64(len(tail))
		totalLen := headLen + partLen + tailLen
		return reader, totalLen, "multipart/form-data; boundary=" + boundary, nil
	}

	var resp Superfile2Resp
	err := p.client.doMultipartPOST(ctx, uploadBase, "/rest/2.0/pcs/superfile2", q, buildBody, &resp)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.IsUploadIDExpired() {
			return fmt.Errorf("%w: %w", ErrBaiduUploadIDExpired, err)
		}
		return fmt.Errorf("baidu upload part %d: %w", partSeq, err)
	}

	if resp.MD5 != "" && !strings.EqualFold(resp.MD5, src.blockList[partSeq]) {
		p.client.log.Error("baidu uploaded part md5 mismatch",
			"partseq", partSeq, "expected", src.blockList[partSeq], "got", resp.MD5)
		return fmt.Errorf("baidu: part %d md5 mismatch (expected %s, got %s)", partSeq, src.blockList[partSeq], resp.MD5)
	}
	return nil
}

func (p *Provider) createFile(
	ctx context.Context,
	remotePath string,
	uploadID string,
	src *uploadSource,
	ts int64,
) (*CreateResp, error) {
	blockJSON, err := json.Marshal(src.blockList)
	if err != nil {
		return nil, fmt.Errorf("baidu: encode create block_list: %w", err)
	}

	q := url.Values{}
	q.Set("method", "create")

	form := url.Values{}
	form.Set("path", remotePath)
	form.Set("size", strconv.FormatInt(src.size, 10))
	form.Set("isdir", "0")
	form.Set("uploadid", uploadID)
	form.Set("block_list", string(blockJSON))
	form.Set("rtype", "3")
	form.Set("local_ctime", strconv.FormatInt(ts, 10))
	form.Set("local_mtime", strconv.FormatInt(ts, 10))

	var resp CreateResp
	if err := p.client.doAPI(ctx, http.MethodPost, "/rest/2.0/xpan/file", q, form, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func entryFromPrecreate(cleanRel string, resp *PrecreateResp, src *uploadSource, ts int64) *provider.Entry {
	sz := src.size
	mtime := ts
	ctime := ts
	etag := src.contentMD5
	if resp != nil && resp.Info != nil {
		if resp.Info.Size > 0 {
			sz = resp.Info.Size
		}
		if resp.Info.Mtime > 0 {
			mtime = resp.Info.Mtime
		}
		if resp.Info.Ctime > 0 {
			ctime = resp.Info.Ctime
		}
		if resp.Info.MD5 != "" {
			etag = resp.Info.MD5
		}
	}
	return &provider.Entry{
		Name:       path.Base(cleanRel),
		Path:       cleanRel,
		Size:       sz,
		IsDir:      false,
		ModTime:    time.Unix(mtime, 0).UTC(),
		CreateTime: time.Unix(ctime, 0).UTC(),
		ETag:       etag,
	}
}

func entryFromCreate(cleanRel string, resp *CreateResp, src *uploadSource, ts int64) *provider.Entry {
	sz := src.size
	mtime := ts
	ctime := ts
	etag := src.contentMD5
	if resp != nil {
		if resp.Size > 0 {
			sz = resp.Size
		}
		if resp.Mtime > 0 {
			mtime = resp.Mtime
		}
		if resp.Ctime > 0 {
			ctime = resp.Ctime
		}
		if resp.MD5 != "" {
			etag = resp.MD5
		}
	}
	return &provider.Entry{
		Name:       path.Base(cleanRel),
		Path:       cleanRel,
		Size:       sz,
		IsDir:      false,
		ModTime:    time.Unix(mtime, 0).UTC(),
		CreateTime: time.Unix(ctime, 0).UTC(),
		ETag:       etag,
	}
}

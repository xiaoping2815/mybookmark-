package pan

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
)

// MaxUploadBytes 是单文件上限（1GB，与 DESIGN.md §8 一致）。
const MaxUploadBytes int64 = 1 << 30

// md5Empty 是空文件的 MD5，空文件上传时作为唯一分片标识。
const md5Empty = "d41d8cd98f00b204e9800998ecf8427e"

// Upload 以 4MB 分片上传文件（precreate → superfile2 × N → create）。
// 由于 precreate 需要预先拿到全部分片 MD5，非可寻址的 reader 会先落到临时文件。
func (c *Client) Upload(ctx context.Context, accessToken, p string, r io.Reader, size int64) error {
	if size > MaxUploadBytes {
		return ErrTooLarge
	}
	tmp, err := os.CreateTemp("", "pan-upload-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}()

	written, hashes, err := spool(tmp, r)
	if err != nil {
		return err
	}
	if size > 0 && written != size {
		return fmt.Errorf("pan: upload size mismatch: declared %d, got %d", size, written)
	}
	if len(hashes) == 0 {
		hashes = []string{md5Empty}
	}

	uploadID, err := c.precreate(ctx, accessToken, p, written, hashes)
	if err != nil {
		return err
	}
	if uploadID == "" {
		// 秒传：服务端已存在相同内容
		return nil
	}
	for seq := range hashes {
		if err := c.uploadChunk(ctx, accessToken, p, uploadID, seq, tmp, written); err != nil {
			return fmt.Errorf("pan: upload chunk %d: %w", seq, err)
		}
	}
	return c.createFile(ctx, accessToken, p, written, uploadID, hashes)
}

// WriteAll 上传一段内存数据（小文件）。
func (c *Client) WriteAll(ctx context.Context, accessToken, p string, data []byte) error {
	return c.Upload(ctx, accessToken, p, bytes.NewReader(data), int64(len(data)))
}

// spool 把 reader 写入临时文件，并按 4MB 计算分片 MD5。
func spool(tmp *os.File, r io.Reader) (int64, []string, error) {
	var (
		total  int64
		buf    = make([]byte, ChunkSize)
		hashes []string
	)
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			if _, werr := tmp.Write(buf[:n]); werr != nil {
				return total, nil, werr
			}
			total += int64(n)
			if total > MaxUploadBytes {
				return total, nil, ErrTooLarge
			}
			sum := md5.Sum(buf[:n])
			hashes = append(hashes, hex.EncodeToString(sum[:]))
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return total, nil, err
		}
	}
	return total, hashes, nil
}

func (c *Client) precreate(ctx context.Context, accessToken, p string, size int64, hashes []string) (string, error) {
	bl, err := json.Marshal(hashes)
	if err != nil {
		return "", err
	}
	form := url.Values{}
	form.Set("path", p)
	form.Set("size", fmt.Sprint(size))
	form.Set("isdir", "0")
	form.Set("autoinit", "1")
	form.Set("block_list", string(bl))

	var out struct {
		UploadID   string            `json:"uploadid"`
		ReturnType int               `json:"return_type"`
		BlockList  []json.RawMessage `json:"block_list"` // 百度返回数字数组（如 [0]），值不使用
	}
	if err := c.postForm(ctx, c.panBase+"/rest/2.0/xpan/file?method=precreate&access_token="+url.QueryEscape(accessToken), form, &out); err != nil {
		return "", err
	}
	if out.ReturnType == 2 {
		return "", nil // 秒传
	}
	if out.UploadID == "" {
		return "", fmt.Errorf("pan: precreate returned empty uploadid")
	}
	return out.UploadID, nil
}

func (c *Client) uploadChunk(ctx context.Context, accessToken, p, uploadID string, seq int, tmp *os.File, total int64) error {
	offset := int64(seq) * ChunkSize
	length := int64(ChunkSize)
	if remain := total - offset; remain < length {
		length = remain
	}
	if length <= 0 {
		return nil
	}
	chunk := make([]byte, length)
	if _, err := tmp.ReadAt(chunk, offset); err != nil {
		return err
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "chunk")
	if err != nil {
		return err
	}
	if _, err := fw.Write(chunk); err != nil {
		return err
	}
	if err := mw.Close(); err != nil {
		return err
	}

	q := url.Values{}
	q.Set("method", "upload")
	q.Set("access_token", accessToken)
	q.Set("type", "tmpfile")
	q.Set("path", p)
	q.Set("uploadid", uploadID)
	q.Set("partseq", fmt.Sprint(seq))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.pcsBase+"/rest/2.0/pcs/superfile2?"+q.Encode(), &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("User-Agent", userAgent)
	// 百度 superfile2 会返回损坏的 gzip 头，Go 透明解压会直接报 "gzip: invalid header"。
	// 关掉压缩协商，按原始字节读。
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := c.stream.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	return c.decode(resp.StatusCode, body, nil, "superfile2")
}

func (c *Client) createFile(ctx context.Context, accessToken, p string, size int64, uploadID string, hashes []string) error {
	bl, err := json.Marshal(hashes)
	if err != nil {
		return err
	}
	form := url.Values{}
	form.Set("path", p)
	form.Set("size", fmt.Sprint(size))
	form.Set("isdir", "0")
	// rtype=1 是“同名冲突时重命名”（会产生 bookmarks_20261123_093727.json 这种副本），
	// rtype=3 才是覆盖，保证同步文件原地更新。
	form.Set("rtype", "3")
	form.Set("uploadid", uploadID)
	form.Set("block_list", string(bl))
	return c.postForm(ctx, c.panBase+"/rest/2.0/xpan/file?method=create&access_token="+url.QueryEscape(accessToken), form, nil)
}

package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// s3 是只覆盖发布所需操作的 S3 客户端（路径风格 + SigV4），省得为此引入整套 SDK。
// 对象名由本程序生成，只含字母、数字、点、横线和斜杠，签名时不需要再编码。
type s3 struct {
	endpoint, accessKey, secretKey, region string
	hc                                     *http.Client
}

func newS3(conf map[string]string) *s3 {
	return &s3{
		endpoint:  strings.TrimRight(conf["DEVX_S3_ENDPOINT"], "/"),
		accessKey: conf["DEVX_S3_ACCESS_KEY"], secretKey: conf["DEVX_S3_SECRET_KEY"], region: conf["DEVX_S3_REGION"],
		hc: &http.Client{Timeout: 10 * time.Minute},
	}
}

// do 发出签名请求，返回状态码、响应体和 Content-Length。
func (s *s3) do(method, key string, body []byte, contentType string) (int, []byte, int64, error) {
	url := s.endpoint + "/" + bucket
	if key != "" {
		url += "/" + key
	}
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, 0, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	s.sign(req, body, time.Now().UTC())
	resp, err := s.hc.Do(req)
	if err != nil {
		return 0, nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, data, resp.ContentLength, err
}

func (s *s3) ensureBucket() error {
	code, _, _, err := s.do(http.MethodHead, "", nil, "")
	if err != nil {
		return fmt.Errorf("检查桶 %s 失败：%w", bucket, err)
	}
	if code == http.StatusNotFound {
		if code, _, _, err = s.do(http.MethodPut, "", nil, ""); err != nil {
			return fmt.Errorf("创建桶 %s 失败：%w", bucket, err)
		}
	}
	if code != http.StatusOK {
		return fmt.Errorf("桶 %s 不可用：HTTP %d", bucket, code)
	}
	return nil
}

// get 读取对象，不存在时返回 nil。
func (s *s3) get(key string) ([]byte, error) {
	code, data, _, err := s.do(http.MethodGet, key, nil, "")
	switch {
	case err != nil:
		return nil, fmt.Errorf("读取 %s 失败：%w", key, err)
	case code == http.StatusNotFound:
		return nil, nil
	case code != http.StatusOK:
		return nil, fmt.Errorf("读取 %s 失败：HTTP %d", key, code)
	}
	return data, nil
}

// put 写入对象并回读大小，防止网关截断。
func (s *s3) put(key string, data []byte, contentType string) error {
	code, _, _, err := s.do(http.MethodPut, key, data, contentType)
	if err != nil {
		return fmt.Errorf("上传 %s 失败：%w", key, err)
	}
	if code != http.StatusOK {
		return fmt.Errorf("上传 %s 失败：HTTP %d", key, code)
	}
	code, _, size, err := s.do(http.MethodHead, key, nil, "")
	if err != nil {
		return fmt.Errorf("核对 %s 失败：%w", key, err)
	}
	if code != http.StatusOK || size != int64(len(data)) {
		return fmt.Errorf("核对 %s 失败：HTTP %d，本地 %d 字节，远端 %d 字节", key, code, len(data), size)
	}
	return nil
}

// sign 按 AWS Signature Version 4 签名。
func (s *s3) sign(req *http.Request, body []byte, now time.Time) {
	stamp, date := now.Format("20060102T150405Z"), now.Format("20060102")
	payload := hexSum(body)
	req.Header.Set("X-Amz-Date", stamp)
	req.Header.Set("X-Amz-Content-Sha256", payload)

	const signed = "host;x-amz-content-sha256;x-amz-date"
	canonical := strings.Join([]string{
		req.Method, req.URL.Path, "",
		"host:" + req.URL.Host, "x-amz-content-sha256:" + payload, "x-amz-date:" + stamp, "",
		signed, payload,
	}, "\n")
	scope := date + "/" + s.region + "/s3/aws4_request"
	toSign := strings.Join([]string{"AWS4-HMAC-SHA256", stamp, scope, hexSum([]byte(canonical))}, "\n")
	key := []byte("AWS4" + s.secretKey)
	for _, part := range []string{date, s.region, "s3", "aws4_request"} {
		key = mac(key, part)
	}
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		s.accessKey, scope, signed, hex.EncodeToString(mac(key, toSign))))
}

func hexSum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func mac(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

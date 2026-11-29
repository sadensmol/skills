package linear

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// assetHost serves the files uploaded to Linear; it needs the API key.
const assetHost = "uploads.linear.app"

// maxFileSize caps one downloaded file.
const maxFileSize = 50 << 20

type UploadFileData struct {
	Name        string
	ContentType string
	Content     []byte
}

// UploadFile stores a file in Linear and returns its asset URL, for a link in an issue or comment.
func (c *Client) UploadFile(ctx context.Context, d UploadFileData) (string, error) {
	var data struct {
		FileUpload struct {
			Success    bool `json:"success"`
			UploadFile *struct {
				UploadURL string `json:"uploadUrl"`
				AssetURL  string `json:"assetUrl"`
				Headers   []struct {
					Key   string `json:"key"`
					Value string `json:"value"`
				} `json:"headers"`
			} `json:"uploadFile"`
		} `json:"fileUpload"`
	}
	q := `mutation FileUpload($contentType: String!, $filename: String!, $size: Int!) { fileUpload(contentType: $contentType, filename: $filename, size: $size) { success uploadFile { uploadUrl assetUrl headers { key value } } } }`
	vars := map[string]any{"contentType": d.ContentType, "filename": d.Name, "size": len(d.Content)}
	if err := c.do(ctx, "FileUpload", q, vars, &data); err != nil {
		return "", err
	}
	upload := data.FileUpload.UploadFile
	if !data.FileUpload.Success || upload == nil {
		return "", errors.New("linear FileUpload: not successful")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, upload.UploadURL, bytes.NewReader(d.Content))
	if err != nil {
		return "", fmt.Errorf("cannot build the upload of %s: %w", d.Name, err)
	}
	req.Header.Set("Content-Type", d.ContentType)
	req.Header.Set("Cache-Control", "public, max-age=31536000")
	for _, h := range upload.Headers {
		req.Header.Set(h.Key, h.Value)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("upload of %s failed: %w", d.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", &HTTPError{Operation: "FileUpload PUT", Status: resp.StatusCode}
	}
	return upload.AssetURL, nil
}

// IsAsset tells whether a link points to a file uploaded to this Linear.
func (c *Client) IsAsset(link string) bool {
	u, err := url.Parse(link)
	if err != nil {
		return false
	}
	if u.Scheme == "https" && strings.EqualFold(u.Hostname(), assetHost) {
		return true
	}
	api, err := url.Parse(c.endpoint)
	return err == nil && u.Scheme == api.Scheme && strings.EqualFold(u.Host, api.Host)
}

// Download reads a file uploaded to Linear. It refuses any other host, so the API key goes only to Linear.
func (c *Client) Download(ctx context.Context, link string) ([]byte, error) {
	if !c.IsAsset(link) {
		return nil, fmt.Errorf("refusing to send the linear api key to %s", link)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, fmt.Errorf("cannot build the download of %s: %w", link, err)
	}
	req.Header.Set("Authorization", c.apiKey)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download of %s failed: %w", link, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &HTTPError{Operation: "Download", Status: resp.StatusCode}
	}
	content, err := io.ReadAll(io.LimitReader(resp.Body, maxFileSize+1))
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", link, err)
	}
	if len(content) > maxFileSize {
		return nil, fmt.Errorf("%s is larger than %d bytes", link, maxFileSize)
	}
	return content, nil
}

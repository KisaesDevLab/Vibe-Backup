package b2

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// ProbePrefix is where write probes land. It sits OUTSIDE every genN
// restic prefix: under compliance Object Lock a probe object cannot be
// deleted for 90 days, so it must never appear inside a repository.
const ProbePrefix = "vibe-backup-probe/"

// ProbeWriteList proves an already-authorized key can really write to and
// list the bucket: upload one tiny object under ProbePrefix, then list it
// back. Capabilities alone don't prove the bucket accepts writes (a
// suspended account or a key scoped to another bucket can still
// authorize). The probe object is ~60 bytes and expires with the bucket's
// default retention.
//
// Request shapes follow Backblaze's b2_get_upload_url, b2_upload_file, and
// b2_list_file_names docs (read 2026-12-06): those document the v4 paths
// and say POST with a JSON body is still accepted; the v2 path used here
// (as by every other call in this package) was NOT confirmed from the docs
// and has only run against a fake. Verify on live B2 first.
func (c *Client) ProbeWriteList(ctx context.Context, bucketID, tag string) error {
	if c.auth == nil {
		return fmt.Errorf("b2: probe before authorize")
	}
	var up struct {
		UploadURL          string `json:"uploadUrl"`
		AuthorizationToken string `json:"authorizationToken"`
	}
	if err := c.call(ctx, "b2_get_upload_url", map[string]any{"bucketId": bucketID}, &up); err != nil {
		return fmt.Errorf("b2: the key could not get an upload address for the bucket: %w", err)
	}
	name := ProbePrefix + safeTag(tag) + "-" + time.Now().UTC().Format("20060102T150405Z")
	body := []byte("vibe-backup write probe " + time.Now().UTC().Format(time.RFC3339) + "\n")
	sum := sha1.Sum(body)
	req, err := http.NewRequestWithContext(ctx, "POST", up.UploadURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", up.AuthorizationToken)
	// name is [a-z0-9-/TZ] only, so it needs no percent-encoding.
	req.Header.Set("X-Bz-File-Name", name)
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("X-Bz-Content-Sha1", hex.EncodeToString(sum[:]))
	req.ContentLength = int64(len(body))
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("b2: probe upload: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("b2: the key could not write to the bucket: %w", parseErr(resp))
	}
	var list struct {
		Files []struct {
			FileName string `json:"fileName"`
		} `json:"files"`
	}
	if err := c.call(ctx, "b2_list_file_names", map[string]any{
		"bucketId": bucketID, "prefix": name, "maxFileCount": 1,
	}, &list); err != nil {
		return fmt.Errorf("b2: the key could not list the bucket: %w", err)
	}
	for _, f := range list.Files {
		if f.FileName == name {
			return nil
		}
	}
	return fmt.Errorf("b2: wrote a test file but could not list it back — the key may be scoped to a different bucket or prefix")
}

func safeTag(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = slugRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if s == "" {
		s = "appliance"
	}
	if len(s) > 40 {
		s = s[:40]
	}
	return s
}

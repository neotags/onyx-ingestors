package confluence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// AttachmentFull is one attachment result from a content/search CQL query
// (type=attachment), carrying everything the attachment stream needs: the
// download link, the media type, the parent container, and the version
// timestamp that drives incremental sync.
type AttachmentFull struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Version struct {
		When time.Time `json:"when"`
	} `json:"version"`
	Space struct {
		Key string `json:"key"`
	} `json:"space"`
	Metadata struct {
		MediaType string `json:"mediaType"`
	} `json:"metadata"`
	Container struct {
		ID    flexID `json:"id"`
		Title string `json:"title"`
		Type  string `json:"type"`
	} `json:"container"`
	Links struct {
		Base     string `json:"base"`
		Download string `json:"download"`
		WebUI    string `json:"webui"`
	} `json:"_links"`
}

// flexID is a Confluence content ID that the API serves as a JSON string for
// pages but as a bare number for some other container types, so decoding
// into a plain string aborts the whole attachment search.
type flexID string

func (f *flexID) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		return nil
	}
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = flexID(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return fmt.Errorf("container id is neither string nor number: %w", err)
	}
	*f = flexID(n.String())
	return nil
}

// AttachmentSearchResult mirrors the shared pagination envelope.
type AttachmentSearchResult struct {
	Results []AttachmentFull `json:"results"`
	Size    int              `json:"size"`
	Links   struct {
		Base string `json:"base"`
		Next string `json:"next"`
	} `json:"_links"`
}

// SearchAttachments runs one attachment-CQL search request. Pagination and
// expand parameters live in cql's URL construction; like SearchPages it must
// only be called for the first batch (continue with SearchAttachmentPageURL).
func (c *Client) SearchAttachments(ctx context.Context, cql string, limit int) (AttachmentSearchResult, error) {
	if limit <= 0 {
		limit = 100
	} else if limit > 100 {
		limit = 100
	}
	u, err := url.Parse(c.apiBase() + "/rest/api/content/search")
	if err != nil {
		return AttachmentSearchResult{}, fmt.Errorf("confluence API URL: %w", err)
	}
	q := u.Query()
	q.Set("cql", cql)
	q.Set("limit", fmt.Sprintf("%d", limit))
	q.Set("expand", "container,metadata.mediaType,version,space")
	u.RawQuery = q.Encode()
	return c.doAttachmentSearch(ctx, u.String())
}

// SearchAttachmentPageURL follows a relative _links.next cursor verbatim —
// same contract as SearchPageURL, returned here so the attachment stream
// shares the pagination discipline.
func (c *Client) SearchAttachmentPageURL(ctx context.Context, next string) (AttachmentSearchResult, error) {
	if !strings.HasPrefix(next, "/rest/") {
		return AttachmentSearchResult{}, fmt.Errorf("refusing non-API next link %q", next)
	}
	return c.doAttachmentSearch(ctx, c.apiBase()+next)
}

func (c *Client) doAttachmentSearch(ctx context.Context, reqURL string) (AttachmentSearchResult, error) {
	var out AttachmentSearchResult
	body, err := c.get(ctx, reqURL, true)
	if err != nil {
		return out, fmt.Errorf("confluence attachment search: %w", err)
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("confluence attachment search: decode response: %w", err)
	}
	for i := range out.Results {
		if out.Results[i].Links.Base == "" {
			out.Results[i].Links.Base = out.Links.Base
		}
	}
	return out, nil
}

// DownloadAttachment fetches the bytes of an attachment, honoring maxBytes
// (0 means unbounded). The response body is capped before any conversion
// happens so a 4 GB video can't OOM the process before the type gate runs.
// Relative download links are resolved against the API base (scoped gateway
// or site, depending on the auth mode). Transport failures, 429 and 5xx are
// retried with the same backoff as API calls; the final HTTP failure is
// returned as *DownloadStatusError so callers can tell auth problems from
// missing files.
func (c *Client) DownloadAttachment(ctx context.Context, downloadLink string, maxBytes int64) ([]byte, error) {
	reqURL := downloadLink
	if !strings.HasPrefix(downloadLink, "http://") && !strings.HasPrefix(downloadLink, "https://") {
		reqURL = c.apiBase() + downloadLink
	}
	var lastErr error
	for attempt := 1; attempt <= maxRequestAttempts; attempt++ {
		body, status, retryAfter, err := c.downloadOnce(ctx, reqURL, maxBytes)
		if err == nil {
			return body, nil
		}
		lastErr = err
		var tooLarge *AttachmentTooLargeError
		retryable := status == 0 || status == http.StatusTooManyRequests || (status >= 500 && status < 600)
		if errors.As(err, &tooLarge) || ctx.Err() != nil || !retryable || attempt == maxRequestAttempts {
			break
		}
		delay := retryDelay(retryAfter, attempt)
		slog.Warn("confluence download failed; retrying",
			"attempt", attempt, "of", maxRequestAttempts, "delay", delay.String(), "error", err)
		if serr := sleepCtx(ctx, delay); serr != nil {
			return nil, serr
		}
	}
	return nil, lastErr
}

// downloadOnce performs a single download attempt. status is 0 for
// transport failures.
func (c *Client) downloadOnce(ctx context.Context, reqURL string, maxBytes int64) ([]byte, int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, 0, "", fmt.Errorf("confluence download request: %w", err)
	}
	c.authorize(req)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, 0, "", fmt.Errorf("confluence download: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return nil, resp.StatusCode, resp.Header.Get("Retry-After"), &DownloadStatusError{
			Status:  resp.StatusCode,
			Message: fmt.Sprintf("%s: %s", resp.Status, strings.TrimSpace(string(snippet))),
		}
	}
	reader := io.Reader(resp.Body)
	if maxBytes > 0 {
		reader = io.LimitReader(resp.Body, maxBytes+1)
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		return nil, 0, "", fmt.Errorf("confluence download: read body: %w", err)
	}
	if maxBytes > 0 && int64(len(body)) > maxBytes {
		return nil, resp.StatusCode, "", &AttachmentTooLargeError{Limit: maxBytes}
	}
	return body, resp.StatusCode, "", nil
}

// DownloadStatusError is a non-200 download response.
type DownloadStatusError struct {
	Status  int
	Message string
}

func (e *DownloadStatusError) Error() string {
	return "confluence download: unexpected status " + e.Message
}

// AttachmentTooLargeError reports an attachment skipped for exceeding the
// configured byte cap. Treated as a skip (scan continues), never run-fatal.
type AttachmentTooLargeError struct {
	Limit int64
}

func (e *AttachmentTooLargeError) Error() string {
	return fmt.Sprintf("attachment exceeds byte cap %d", e.Limit)
}

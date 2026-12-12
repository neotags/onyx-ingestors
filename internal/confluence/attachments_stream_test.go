package confluence

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"onyx-ingestor/internal/onyx"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// attachmentJSON builds one attachment result as returned by content/search
// with expand=container,metadata.mediaType,version,space.
func attachmentJSON(id, title, pageID, pageTitle, media, download, when string) string {
	return `{
      "id": "` + id + `",
      "title": "` + title + `",
      "version": {"when": "` + when + `"},
      "metadata": {"mediaType": "` + media + `"},
      "container": {"id": "` + pageID + `", "title": "` + pageTitle + `", "type": "page"},
      "_links": {
        "download": "` + download + `",
        "webui": "/pages/viewpageattachments.action?pageId=` + pageID + `"
      }
    }`
}

// attachmentTransport serves the page phase (type=page) with the standard
// two-batch fixture, then the attachment phase (type=attachment) with
// searchBody, and per-path download bodies. Anything else fails loudly so
// the test proves the stream only touches the URLs it should.
func attachmentTransport(searchBody string, downloads map[string]string) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/wiki/rest/api/content/search" {
			if !strings.Contains(r.URL.Query().Get("cql"), "type=attachment") {
				return cannedResponse(http.StatusOK, `{"results": [`+
					pageJSON("1", "First", "<p>One</p>", "https://ex.atlassian.net/wiki", "/x/1", "2024-05-01T10:00:00.000Z")+
					`], "size": 1, "_links": {}}`), nil
			}
			return cannedResponse(http.StatusOK, searchBody), nil
		}
		if body, ok := downloads[r.URL.Path]; ok {
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     make(http.Header),
				Request:    r,
			}, nil
		}
		return cannedResponse(http.StatusNotFound, "unexpected URL "+r.URL.Path), nil
	})
}

func withAttachments(src *Source, types map[string]bool) {
	src.SetAttachments(AttachmentOptions{
		Enabled:  true,
		Types:    types,
		MaxBytes: 1 << 20,
		MaxChars: 100_000,
	})
}

func TestStreamAttachmentsEmitsDocuments(t *testing.T) {
	drawio := `<?xml version="1.0"?><mxfile><diagram name="P"><mxGraphModel><root>` +
		`<mxCell id="a" value="专线网关 拓扑"/>` +
		`</root></mxGraphModel></diagram></mxfile>`
	search := `{"results": [` +
		attachmentJSON("att1", "design.pdf", "1", "First", "application/pdf", "/download/att1", "2024-06-01T10:00:00.000Z") + `,` +
		attachmentJSON("att2", "topology.drawio", "2", "Second", "application/vnd.jgraph.mxfile", "/download/att2", "2024-06-02T10:00:00.000Z") + `,` +
		attachmentJSON("att3", "photo.png", "2", "Second", "image/png", "/download/att3", "2024-06-03T10:00:00.000Z") +
		`], "size": 3, "_links": {}}`

	pdfPayload := "%PDF-1.4 fake" // anymd will fail on this; drawio must still win
	src := newTestSource(t, attachmentTransport(search, map[string]string{
		"/wiki/download/att1": pdfPayload,
		"/wiki/download/att2": drawio,
		"/wiki/download/att3": "png-bytes",
	}), 2, 1)
	withAttachments(src, map[string]bool{"pdf": true, "drawio": true})

	docs := collectDocs(t, src)

	// 1 page (truncated by maxPages=1 batch window? no: pagedTransport isn't
	// in play here — the fixture transport serves only attachment search, so
	// the page phase just gets the single error-free search body).
	// Assert only on the attachment docs.
	var pageDocs, attDocs int
	for _, d := range docs {
		if strings.HasPrefix(d.ID, "confluence-att") {
			attDocs++
			if d.ID == "confluence-att2" {
				assert.Equal(t, "Second — topology.drawio", d.Title)
				assert.Contains(t, d.Sections[0].Text, "专线网关 拓扑")
				assert.Equal(t, "2", d.Metadata["parent_page_id"])
				assert.Equal(t, "drawio", d.Metadata["extension"])
				require.NotNil(t, d.DocUpdatedAt)
				assert.True(t, d.DocUpdatedAt.Equal(mustTime(t, "2024-06-02T10:00:00.000Z")))
			}
			continue
		}
		pageDocs++
	}
	assert.Equal(t, 1, attDocs, "only the drawio converts; pdf payload is corrupt, png is declined: %v", docs)
	assert.Equal(t, 1, pageDocs, "page phase emits the fixture page")
}

func TestAttachmentCQLRewrite(t *testing.T) {
	assert.Equal(t,
		"type=attachment and space = 'ENG' and type=attachment",
		attachmentCQL("type=page and space = 'ENG' and type=page"))
	assert.Equal(t, "type=attachment order by created",
		attachmentCQL("type=page order by created"))
}

func TestDownloadAttachmentByteCap(t *testing.T) {
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       io.NopCloser(strings.NewReader(strings.Repeat("x", 4096))),
			Header:     make(http.Header),
			Request:    r,
		}, nil
	})
	client, err := NewClient(Options{
		BaseURL: "https://ex.atlassian.net/wiki",
		Auth:    Auth{Mode: ModeBasic, Username: "u@x.com", Token: "t"},
	}, &http.Client{Transport: transport})
	require.NoError(t, err)

	_, err = client.DownloadAttachment(t.Context(), "/download/big", 1024)
	var tooLarge *AttachmentTooLargeError
	require.ErrorAs(t, err, &tooLarge)

	got, err := client.DownloadAttachment(t.Context(), "/download/ok", 8192)
	require.NoError(t, err)
	assert.Len(t, got, 4096)
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, s)
	require.NoError(t, err)
	return ts
}

// statusTransport serves the page phase normally and a fixed attachment
// search, answering every download with the given status.
func statusTransport(searchBody string, status int, downloads *int) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/wiki/rest/api/content/search" {
			if !strings.Contains(r.URL.Query().Get("cql"), "type=attachment") {
				return cannedResponse(http.StatusOK, `{"results": [], "size": 0, "_links": {}}`), nil
			}
			return cannedResponse(http.StatusOK, searchBody), nil
		}
		*downloads++
		return cannedResponse(status, "nope"), nil
	})
}

func twoAttachments() string {
	return `{"results": [` +
		attachmentJSON("a1", "one.txt", "1", "P", "text/plain", "/download/a1", "2024-06-01T10:00:00.000Z") + `,` +
		attachmentJSON("a2", "two.txt", "1", "P", "text/plain", "/download/a2", "2024-06-02T10:00:00.000Z") +
		`], "size": 2, "_links": {}}`
}

func TestAttachmentAuthFailureAbortsRun(t *testing.T) {
	n := 0
	src := newTestSource(t, statusTransport(twoAttachments(), http.StatusForbidden, &n), 2, 1)
	withAttachments(src, map[string]bool{"txt": true})
	err := src.Stream(t.Context(), func(onyx.Document) error { return nil })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read:attachment:confluence")
	assert.Equal(t, 1, n, "must not keep hammering after a 403")
}

func TestAttachmentNotFoundIsSkipped(t *testing.T) {
	n := 0
	src := newTestSource(t, statusTransport(twoAttachments(), http.StatusNotFound, &n), 2, 1)
	withAttachments(src, map[string]bool{"txt": true})
	require.NoError(t, src.Stream(t.Context(), func(onyx.Document) error { return nil }))
	assert.Equal(t, 2, n)
	assert.Zero(t, src.AttachmentFailures(), "a deleted file is not a failure")
}

func TestAttachmentTransientFailureRetriesThenCountsAgainstBudget(t *testing.T) {
	noSleep(t)
	n := 0
	src := newTestSource(t, statusTransport(twoAttachments(), http.StatusServiceUnavailable, &n), 2, 1)
	src.SetAttachments(AttachmentOptions{Enabled: true, Types: map[string]bool{"txt": true}, MaxFailures: 5})
	require.NoError(t, src.Stream(t.Context(), func(onyx.Document) error { return nil }))
	assert.Equal(t, 2*maxRequestAttempts, n, "each file retried to the attempt limit")
	assert.Equal(t, 2, src.AttachmentFailures())

	// Budget 1: the second failure aborts.
	n = 0
	src = newTestSource(t, statusTransport(twoAttachments(), http.StatusServiceUnavailable, &n), 2, 1)
	src.SetAttachments(AttachmentOptions{Enabled: true, Types: map[string]bool{"txt": true}, MaxFailures: 1})
	require.Error(t, src.Stream(t.Context(), func(onyx.Document) error { return nil }))
}

func TestAttachmentMaxRequestsStopsScan(t *testing.T) {
	searches := 0
	tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Query().Get("cql"), "type=attachment") {
			searches++
			return cannedResponse(http.StatusOK, `{"results": [`+
				attachmentJSON("a"+strings.Repeat("x", searches), "n.png", "1", "P", "image/png", "/d", "2024-06-01T10:00:00.000Z")+
				`], "size": 1, "_links": {"next": "/rest/api/content/search?cql=type%3Dattachment&cursor=c"}}`), nil
		}
		return cannedResponse(http.StatusOK, `{"results": [], "size": 0, "_links": {}}`), nil
	})
	src := newTestSource(t, tr, 2, 1)
	src.SetAttachments(AttachmentOptions{Enabled: true, MaxRequests: 2})
	require.NoError(t, src.Stream(t.Context(), func(onyx.Document) error { return nil }))
	assert.Equal(t, 2, searches)
}

func TestAttachmentCQLWithoutTypePageDisablesStream(t *testing.T) {
	assert.Equal(t, "", attachmentCQL("type in (page, blogpost) and space = 'ENG'"))
}

func TestAttachmentIncrementalCutoffSkipsOld(t *testing.T) {
	n := 0
	src := newTestSource(t, statusTransport(twoAttachments(), http.StatusOK, &n), 2, 1)
	src.since = mustTime(t, "2024-06-01T12:00:00Z") // a1 older, a2 newer
	newestFirst := `{"results": [` +
		attachmentJSON("a2", "two.txt", "1", "P", "text/plain", "/download/a2", "2024-06-02T10:00:00.000Z") + `,` +
		attachmentJSON("a1", "one.txt", "1", "P", "text/plain", "/download/a1", "2024-06-01T10:00:00.000Z") +
		`], "size": 2, "_links": {}}`
	src = newTestSource(t, statusTransport(newestFirst, http.StatusOK, &n), 2, 1)
	src.since = mustTime(t, "2024-06-01T12:00:00Z")
	withAttachments(src, map[string]bool{"txt": true})
	var ids []string
	require.NoError(t, src.Stream(t.Context(), func(d onyx.Document) error { ids = append(ids, d.ID); return nil }))
	assert.Equal(t, []string{"confluence-a2"}, ids)
	assert.Equal(t, 1, n, "the stale attachment is never downloaded")
}

func TestMapAttachmentMetadata(t *testing.T) {
	att := AttachmentFull{ID: "9", Title: "spec.docx"}
	att.Container.ID, att.Container.Title = "7", "Design"
	att.Space.Key = "DOCS"
	att.Links.Base, att.Links.WebUI = "https://ex.atlassian.net/wiki", "/x"
	d := MapAttachment(att, "body")
	assert.Equal(t, "confluence-9", d.ID)
	assert.Equal(t, "Design — spec.docx", d.Title)
	assert.Equal(t, "7", d.Metadata["parent_page_id"])
	assert.Equal(t, "DOCS", d.Metadata["space"])
	assert.Equal(t, "Design", d.Metadata["parent_page_title"])
	assert.Equal(t, "docx", d.Metadata["extension"])
	assert.Equal(t, "https://ex.atlassian.net/wiki/x", d.Sections[0].Link)
	assert.Nil(t, d.DocUpdatedAt)
}

func TestAttachmentSearchToleratesNumericContainerID(t *testing.T) {
	search := `{"results": [` +
		attachmentJSON("a1", "n.txt", "1", "First", "text/plain", "/download/a1", "2024-06-01T10:00:00.000Z") + `,` +
		`{"id": "a2", "title": "m.txt", "version": {"when": "2024-06-02T10:00:00.000Z"},
		  "metadata": {"mediaType": "text/plain"},
		  "container": {"id": 12345, "title": "Whiteboard", "type": "whiteboard"},
		  "_links": {"download": "/download/a2"}}` +
		`], "size": 2, "_links": {}}`
	src := newTestSource(t, attachmentTransport(search, map[string]string{
		"/wiki/download/a1": "one",
		"/wiki/download/a2": "two",
	}), 2, 1)
	withAttachments(src, map[string]bool{"txt": true})

	byID := map[string]onyx.Document{}
	for _, d := range collectDocs(t, src) {
		byID[d.ID] = d
	}
	require.Contains(t, byID, "confluence-a1")
	require.Contains(t, byID, "confluence-a2", "a numeric container id must not abort the attachment search")
	assert.Equal(t, "1", byID["confluence-a1"].Metadata["parent_page_id"])
	md := byID["confluence-a2"].Metadata
	assert.NotContains(t, md, "parent_page_id", "a whiteboard id is not a page id")
	assert.Equal(t, "12345", md["parent_id"])
	assert.Equal(t, "whiteboard", md["parent_type"])
	assert.NotContains(t, md, "parent_page_title")
	assert.Equal(t, "Whiteboard", md["parent_title"])
}

func TestMapAttachmentContainerKinds(t *testing.T) {
	for _, tc := range []struct {
		typ      string
		pageLike bool
	}{
		{"", true}, {"page", true}, {"blogpost", true},
		{"whiteboard", false}, {"database", false}, {"somethingnew", false},
	} {
		att := AttachmentFull{ID: "9", Title: "a.txt"}
		att.Container.ID, att.Container.Title, att.Container.Type = "42", "Parent", tc.typ
		md := MapAttachment(att, "body").Metadata
		if tc.pageLike {
			assert.Equal(t, "42", md["parent_page_id"], tc.typ)
			assert.Equal(t, "Parent", md["parent_page_title"], tc.typ)
			assert.NotContains(t, md, "parent_id", tc.typ)
			assert.NotContains(t, md, "parent_type", tc.typ)
			continue
		}
		assert.NotContains(t, md, "parent_page_id", tc.typ)
		assert.NotContains(t, md, "parent_page_title", tc.typ)
		assert.Equal(t, "42", md["parent_id"], tc.typ)
		assert.Equal(t, "Parent", md["parent_title"], tc.typ)
		assert.Equal(t, tc.typ, md["parent_type"], tc.typ)
	}
}

func TestFlexIDUnmarshal(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    flexID
		wantErr bool
	}{
		{`"7"`, "7", false},
		{`7`, "7", false},
		{`null`, "", false},
		{`true`, "", true},
		{`{"a":1}`, "", true},
	} {
		var got flexID
		err := json.Unmarshal([]byte(tc.in), &got)
		if tc.wantErr {
			assert.Error(t, err, tc.in)
			continue
		}
		require.NoError(t, err, tc.in)
		assert.Equal(t, tc.want, got, tc.in)
	}
}

func TestSearchAttachmentsExpandsSpace(t *testing.T) {
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, "container,metadata.mediaType,version,space", r.URL.Query().Get("expand"))
		return cannedResponse(http.StatusOK, `{"results": [{"id": "9", "title": "a.pdf", "space": {"key": "DOCS"}}], "size": 1, "_links": {}}`), nil
	})}
	c, err := NewClient(Options{BaseURL: "https://ex.atlassian.net/wiki", Auth: basicAuth()}, hc)
	require.NoError(t, err)

	res, err := c.SearchAttachments(t.Context(), "type=attachment", 50)
	require.NoError(t, err)
	require.Len(t, res.Results, 1)
	assert.Equal(t, "DOCS", res.Results[0].Space.Key)
}

func TestMissingSpaceKeyWarnsOncePerStream(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	search := `{"results": [` +
		attachmentJSON("a1", "n.txt", "1", "First", "text/plain", "/download/a1", "2024-06-01T10:00:00.000Z") + `,` +
		attachmentJSON("a2", "m.txt", "1", "First", "text/plain", "/download/a2", "2024-06-02T10:00:00.000Z") +
		`], "size": 2, "_links": {}}`
	src := newTestSource(t, attachmentTransport(search, map[string]string{
		"/wiki/download/a1": "one",
		"/wiki/download/a2": "two",
	}), 2, 1)
	withAttachments(src, map[string]bool{"txt": true})

	docs := collectDocs(t, src)
	for _, d := range docs {
		_, has := d.Metadata["space"]
		assert.False(t, has, "doc %s must not carry an empty space tag", d.ID)
	}
	out := buf.String()
	assert.Equal(t, 1, strings.Count(out, "pages emitted without a space tag"), out)
	assert.Equal(t, 1, strings.Count(out, "attachments emitted without a space tag"), out)
	assert.Contains(t, out, "attachments=2")
}

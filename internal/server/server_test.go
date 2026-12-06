package server

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"readroom/internal/fetch"
	"readroom/internal/store"
)

// A 1x1 PNG, served as the article's image.
var pixel = []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0x0d, 'I', 'H', 'D', 'R', 0, 0, 0, 1, 0, 0, 0, 1, 8, 6, 0, 0, 0,
	0x1f, 0x15, 0xc4, 0x89, 0, 0, 0, 0x0d, 'I', 'D', 'A', 'T', 0x78, 0x9c, 0x62, 0, 1, 0, 0, 5, 0, 1, 0x0d, 0x0a, 0x2d, 0xb4,
	0, 0, 0, 0, 'I', 'E', 'N', 'D', 0xae, 0x42, 0x60, 0x82}

// origin is a fake website: a feed with one excerpt-only item, the full article, and an image.
func origin(t *testing.T) *httptest.Server {
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("/feed.xml", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Origin Blog</title><link>%[1]s/</link>
<item><title>Hello &amp; welcome</title><link>%[1]s/hello</link><guid>hello-1</guid>
<pubDate>Mon, 02 Nov 2026 10:00:00 GMT</pubDate>
<description>&lt;p&gt;Short excerpt.&lt;/p&gt;&lt;script&gt;alert(1)&lt;/script&gt;</description></item>
<item><title>Old post</title><link>%[1]s/old</link><guid>old-1</guid>
<pubDate>Mon, 05 Jan 2026 10:00:00 GMT</pubDate><description>Old excerpt.</description></item>
</channel></rss>`, srv.URL)
	})
	article := func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><head><title>Hello</title></head><body><nav>Menu</nav><article><h1>Hello</h1>`+
			strings.Repeat(`<p>This is the full text of the article, which is much longer than the feed's excerpt.</p>`, 12)+
			`<p><img src="/pixel.png" alt="A pixel"><br>Line &amp; break</p></article></body></html>`)
	}
	mux.HandleFunc("/hello", article)
	mux.HandleFunc("/old", article)
	// A page that sends its whole text but hides most of it until a script shows it.
	mux.HandleFunc("/metered", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><head><title>Metered</title></head><body><article><h1>Metered</h1>`+
			strings.Repeat(`<p>The opening of the article, which every visitor is shown straight away.</p>`, 4)+
			`<div style="display: none">`+strings.Repeat(`<p>The rest of the article, sent to everybody but hidden by a style.</p>`, 20)+
			`<p>The very last sentence.</p></div></article></body></html>`)
	})
	mux.HandleFunc("/pixel.png", func(w http.ResponseWriter, r *http.Request) { w.Write(pixel) })
	// A home page that advertises the feed, an address that moved for good, and one that is gone.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `<html><head><title>Origin</title><link rel="alternate" type="application/rss+xml" href="/feed.xml"></head><body>Welcome</body></html>`)
	})
	mux.HandleFunc("/moved.xml", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/feed.xml", http.StatusMovedPermanently)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

type app struct {
	t   *testing.T
	url string
}

func newApp(t *testing.T, set ...func(*Server)) *app {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := New(st, fetch.New(st, time.Hour, log), "secret", log)
	server.SummaryMinChars = 600 // the test article is about 1,100 characters
	for _, fn := range set {
		fn(server)
	}
	srv := httptest.NewServer(server.Handler())
	t.Cleanup(srv.Close)
	return &app{t: t, url: srv.URL}
}

// call makes an authenticated API request and decodes the JSON reply into out.
func (a *app) call(method, path string, body, out any) *http.Response {
	a.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, a.url+path, rd)
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(data))
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			a.t.Fatalf("%s %s: status %d, body %q: %v", method, path, resp.StatusCode, data, err)
		}
	}
	return resp
}

func (a *app) waitPreserved(id int64) store.Entry {
	a.t.Helper()
	var e store.Entry
	for i := 0; i < 100; i++ {
		a.call("GET", fmt.Sprintf("/api/v1/entries/%d", id), nil, &e)
		if e.Preserved {
			return e
		}
		time.Sleep(50 * time.Millisecond)
	}
	a.t.Fatalf("entry %d was never preserved (error: %q)", id, e.PreserveError)
	return e
}

func TestAuthRequired(t *testing.T) {
	a := newApp(t)
	resp, _ := http.Get(a.url + "/api/v1/feeds")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("API without token: got %d, want 401", resp.StatusCode)
	}
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, _ = noFollow.Get(a.url + "/")
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("web without cookie: got %d to %q, want redirect to /login", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestFeedLifecycle(t *testing.T) {
	a, site := newApp(t), origin(t)

	// Adding a feed fetches it immediately.
	var feed store.Feed
	resp := a.call("POST", "/api/v1/feeds", map[string]any{"url": site.URL + "/feed.xml", "category": "Tech", "keep_days": 0, "unread": "all"}, &feed)
	if resp.StatusCode != http.StatusCreated || feed.Title != "Origin Blog" || feed.Total != 2 || feed.Category != "Tech" {
		t.Fatalf("create feed: status %d, feed %+v", resp.StatusCode, feed)
	}

	// Rename, recategorise, and keep copies only of articles since October.
	a.call("PATCH", "/api/v1/feeds/1", map[string]any{
		"title": "My Blog", "category": "Reading", "preserve": true, "preserve_since": "2026-10-01"}, &feed)
	if feed.Title != "My Blog" || feed.FeedTitle != "Origin Blog" || feed.Category != "Reading" ||
		!feed.Preserve || feed.PreserveSince == nil || *feed.PreserveSince != "2026-10-01T00:00:00Z" {
		t.Fatalf("update feed: %+v", feed)
	}
	// An empty title falls back to the feed's own.
	a.call("PATCH", "/api/v1/feeds/1", map[string]any{"title": ""}, &feed)
	if feed.Title != "Origin Blog" {
		t.Fatalf("reset title: got %q", feed.Title)
	}
	if resp := a.call("PATCH", "/api/v1/feeds/1", map[string]any{"preserve_since": "soon"}, nil); resp.StatusCode != 400 {
		t.Fatalf("bad preserve_since: got %d, want 400", resp.StatusCode)
	}

	var list struct{ Entries []store.Entry }
	a.call("GET", "/api/v1/entries?read=false", nil, &list)
	if len(list.Entries) != 2 || list.Entries[0].Title != "Hello & welcome" {
		t.Fatalf("entries: %+v", list.Entries)
	}
	newID, oldID := list.Entries[0].ID, list.Entries[1].ID

	// The new article is preserved from the full page with its image; the script is gone.
	e := a.waitPreserved(newID)
	body := *e.PreservedContent
	if !strings.Contains(body, "full text of the article") || !strings.Contains(body, `src="/assets/`) ||
		strings.Contains(body, "Menu") || strings.Contains(e.Content, "alert") {
		t.Fatalf("preserved content wrong:\nfeed: %s\npreserved: %s", e.Content, body)
	}
	// The January article predates preserve_since, so it is left alone…
	var old store.Entry
	a.call("GET", fmt.Sprintf("/api/v1/entries/%d", oldID), nil, &old)
	if old.Preserved {
		t.Fatal("article older than preserve_since was preserved")
	}
	// …until it is requested explicitly.
	a.call("POST", fmt.Sprintf("/api/v1/entries/%d/preserve", oldID), nil, nil)
	a.waitPreserved(oldID)

	// The image is served from the database.
	sha := body[strings.Index(body, "/assets/")+8:][:64]
	req, _ := http.NewRequest("GET", a.url+"/assets/"+sha, nil)
	req.Header.Set("Authorization", "Bearer secret")
	img, _ := http.DefaultClient.Do(req)
	if got, _ := io.ReadAll(img.Body); !bytes.Equal(got, pixel) || img.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("asset: %d bytes, type %q", len(got), img.Header.Get("Content-Type"))
	}

	// Excerpts: the feed's teaser where it has a short one.
	if e.Excerpt != "Short excerpt." || old.Excerpt != "Old excerpt." {
		t.Fatalf("excerpts: %q and %q", e.Excerpt, old.Excerpt)
	}
	if e.TextLength < 900 {
		t.Fatalf("text_length after preservation: %d", e.TextLength)
	}

	// A new feed has AI summaries on; with them off, nothing of it is queued.
	if !feed.AISummary {
		t.Fatal("ai_summary is not on for a new feed")
	}
	a.call("PATCH", "/api/v1/feeds/1", map[string]any{"ai_summary": false}, &feed)
	var queue struct {
		Entries   []pendingSummary
		Remaining int
	}
	a.call("GET", "/api/v1/summaries/pending", nil, &queue)
	if feed.AISummary || len(queue.Entries) != 0 || queue.Remaining != 0 {
		t.Fatalf("queue with summaries off: %+v", queue)
	}
	a.call("PATCH", "/api/v1/feeds/1", map[string]any{"ai_summary": true}, &feed)
	if !feed.AISummary {
		t.Fatal("ai_summary not stored")
	}
	// Both articles are preserved and long enough now; newest first, plain text, truncated on request.
	a.call("GET", "/api/v1/summaries/pending?max_chars=200", nil, &queue)
	if len(queue.Entries) != 2 || queue.Remaining != 2 || queue.Entries[0].ID != newID {
		t.Fatalf("queue: %+v", queue)
	}
	first := queue.Entries[0]
	if !first.Truncated || len([]rune(first.Text)) != 200 || strings.Contains(first.Text, "<") ||
		!strings.Contains(first.Text, "full text of the article") || first.Title != "Hello & welcome" {
		t.Fatalf("queue item: %+v", first)
	}
	// A client stepping through one at a time can skip an article it could not summarise.
	a.call("GET", fmt.Sprintf("/api/v1/summaries/pending?limit=1&exclude=%d", newID), nil, &queue)
	if len(queue.Entries) != 1 || queue.Entries[0].ID != oldID || queue.Remaining != 1 {
		t.Fatalf("queue with exclude: %+v", queue)
	}
	// Writing a summary takes the article out of the queue; deleting it puts it back.
	if resp := a.call("PUT", fmt.Sprintf("/api/v1/entries/%d/summary", oldID),
		map[string]any{"summary": "Old news.", "model": "test"}, nil); resp.StatusCode != 200 {
		t.Fatalf("put summary: %d", resp.StatusCode)
	}
	if resp := a.call("PUT", fmt.Sprintf("/api/v1/entries/%d/summary", oldID), map[string]any{"summary": " "}, nil); resp.StatusCode != 400 {
		t.Fatalf("empty summary: got %d, want 400", resp.StatusCode)
	}
	a.call("GET", "/api/v1/summaries/pending", nil, &queue)
	if len(queue.Entries) != 1 || queue.Entries[0].ID != newID {
		t.Fatalf("queue after one summary: %+v", queue)
	}
	if resp := a.call("DELETE", fmt.Sprintf("/api/v1/entries/%d/summary", oldID), nil, nil); resp.StatusCode != 204 {
		t.Fatalf("delete summary: %d", resp.StatusCode)
	}
	a.call("GET", "/api/v1/summaries/pending?feed_id=1", nil, &queue)
	if queue.Remaining != 2 {
		t.Fatalf("queue after deleting the summary: %+v", queue)
	}

	// Summary, read and starred are set through PATCH.
	a.call("PATCH", fmt.Sprintf("/api/v1/entries/%d", newID),
		map[string]any{"summary": "A greeting.", "summary_model": "test", "read": true, "starred": true}, &e)
	if e.Summary != "A greeting." || !e.Read || !e.Starred {
		t.Fatalf("patch entry: %+v", e)
	}
	// Reading stamps the time; marking unread clears it.
	if e.ReadAt == nil {
		t.Fatal("read entry has no read_at")
	}
	var unread store.Entry
	a.call("PATCH", fmt.Sprintf("/api/v1/entries/%d", newID), map[string]any{"read": false}, &unread)
	if unread.Read || unread.ReadAt != nil {
		t.Fatalf("after marking unread: read %v, read_at %v", unread.Read, unread.ReadAt)
	}
	a.call("PATCH", fmt.Sprintf("/api/v1/entries/%d", newID), map[string]any{"read": true}, &e)
	// How long a feed keeps its articles is a setting; the test feed keeps them forever.
	var kept store.Feed
	a.call("PATCH", fmt.Sprintf("/api/v1/feeds/%d", feed.ID), map[string]any{"keep_days": 3650}, &kept)
	if kept.KeepDays != 3650 {
		t.Fatalf("keep_days after PATCH: %d", kept.KeepDays)
	}
	if resp := a.call("PATCH", fmt.Sprintf("/api/v1/feeds/%d", feed.ID), map[string]any{"keep_days": -1}, nil); resp.StatusCode != 400 {
		t.Fatalf("negative keep_days: got %d, want 400", resp.StatusCode)
	}
	a.call("PATCH", fmt.Sprintf("/api/v1/feeds/%d", feed.ID), map[string]any{"keep_days": 0, "unread": "all"}, &kept)

	// Marking "this and older" touches only unread articles from that one down, and can be undone.
	var marked struct {
		Marked int     `json:"marked"`
		IDs    []int64 `json:"ids"`
	}
	a.call("POST", "/api/v1/entries/mark-read", map[string]any{"through": oldID}, &marked)
	if marked.Marked != 1 || len(marked.IDs) != 1 || marked.IDs[0] != oldID {
		t.Fatalf("mark read through the old entry: %+v", marked)
	}
	if resp := a.call("POST", "/api/v1/entries/mark-read", map[string]any{"through": 999}, nil); resp.StatusCode != 404 {
		t.Fatalf("mark read through a missing entry: got %d, want 404", resp.StatusCode)
	}
	a.call("POST", "/api/v1/entries/mark-unread", map[string]any{"ids": marked.IDs}, &marked)
	if marked.Marked != 1 {
		t.Fatalf("undo mark read: %+v", marked)
	}
	// The article page says when it was this very visit that marked the article read,
	// which is what lets the list offer to undo it; a second visit does not.
	for visit, want := range []bool{true, false} {
		resp := a.call("GET", fmt.Sprintf("/entries/%d", oldID), nil, nil)
		page, _ := io.ReadAll(resp.Body)
		if got := bytes.Contains(page, []byte(" data-first-read")); resp.StatusCode != 200 || got != want {
			t.Fatalf("article page, visit %d: status %d, data-first-read %v, want %v", visit+1, resp.StatusCode, got, want)
		}
	}
	a.call("POST", "/api/v1/entries/mark-unread", map[string]any{"ids": []int64{oldID}}, &marked)
	if marked.Marked != 1 {
		t.Fatalf("undo opening an article: %+v", marked)
	}
	a.call("GET", "/api/v1/entries?summary=missing", nil, &list)
	if len(list.Entries) != 1 || list.Entries[0].ID != oldID {
		t.Fatalf("summary=missing: %+v", list.Entries)
	}

	// Readlist and its exports.
	var rl store.Readlist
	a.call("POST", "/api/v1/readlists", map[string]any{"name": "Weekend"}, &rl)
	if resp := a.call("PUT", fmt.Sprintf("/api/v1/readlists/%d/entries/%d", rl.ID, newID), nil, nil); resp.StatusCode != 204 {
		t.Fatalf("add to readlist: %d", resp.StatusCode)
	}
	// Lists report membership, so a row can mark it like a star or a local copy.
	a.call("GET", "/api/v1/entries", nil, &list)
	for _, item := range list.Entries {
		if item.InReadlist != (item.ID == newID) {
			t.Fatalf("entry %d: in_readlist = %v", item.ID, item.InReadlist)
		}
	}
	if resp := a.call("PUT", fmt.Sprintf("/api/v1/readlists/%d/entries/999", rl.ID), nil, nil); resp.StatusCode != 404 {
		t.Fatalf("add missing entry: got %d, want 404", resp.StatusCode)
	}
	epub, _ := io.ReadAll(a.call("GET", fmt.Sprintf("/api/v1/readlists/%d/export?format=epub", rl.ID), nil, nil).Body)
	checkEPUB(t, epub)
	md, _ := io.ReadAll(a.call("GET", fmt.Sprintf("/api/v1/readlists/%d/export?format=md", rl.ID), nil, nil).Body)
	if !strings.Contains(string(md), "# Hello & welcome") || strings.Contains(string(md), "A greeting.") ||
		!strings.Contains(string(md), "]("+a.url+"/assets/"+sha) {
		t.Fatalf("markdown export:\n%s", md)
	}

	// Whole-collection snapshot opens as a database holding everything.
	db, _ := io.ReadAll(a.call("GET", "/api/v1/export/db", nil, nil).Body)
	snap := filepath.Join(t.TempDir(), "snap.db")
	if err := os.WriteFile(snap, db, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(snap)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if got, _ := st.Entries(context.Background(), store.EntryFilter{}); len(got) != 2 {
		t.Fatalf("snapshot has %d entries, want 2", len(got))
	}
	if _, err := st.Asset(context.Background(), sha); err != nil {
		t.Fatalf("snapshot is missing the image: %v", err)
	}

	// Every page renders.
	for _, path := range []string{"/", "/?view=unread", "/?view=all", "/?view=starred", "/?feed_id=1", "/?category=Reading", "/?q=hello",
		fmt.Sprintf("/?readlist_id=%d", rl.ID), "/browse", "/feeds", "/readlists", fmt.Sprintf("/entries/%d", newID),
		"/manifest.webmanifest", "/icon/192.png", "/static/app.css", "/login"} {
		req, _ := http.NewRequest("GET", a.url+path, nil)
		req.AddCookie(&http.Cookie{Name: cookieName, Value: "secret"})
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		page, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if path == "/login" { // already signed in
			if resp.StatusCode != http.StatusSeeOther {
				t.Errorf("GET %s: got %d, want redirect", path, resp.StatusCode)
			}
			continue
		}
		// Home leads to the categories, and to everything only through its search.
		if path == "/" && (!bytes.Contains(page, []byte(`<a class="rowbtn" href="/?category=Reading">`)) ||
			!bytes.Contains(page, []byte("Search all articles")) || bytes.Contains(page, []byte(`id="entries"`))) {
			t.Errorf("GET %s: expected the categories and a search, not a list of articles", path)
		}
		if path == "/?view=unread" && !bytes.Contains(page, []byte(`id="views"`)) {
			t.Errorf("GET %s: expected the list of everything unread", path)
		}
		// The list marks model-written summaries and falls back to the feed's teaser.
		if path == "/?view=all" && (!bytes.Contains(page, []byte(`class="ai"`)) || !bytes.Contains(page, []byte("A greeting.")) ||
			!bytes.Contains(page, []byte("Old excerpt."))) {
			t.Errorf("GET %s: expected an AI-marked summary and a plain excerpt", path)
		}
		// Only a readlist offers to remove its rows.
		if inList := strings.Contains(path, "readlist_id"); bytes.Contains(page, []byte(`data-action="remove-from-list"`)) != inList {
			t.Errorf("GET %s: remove-from-readlist button present = %v, want %v", path, !inList, inList)
		}
		if resp.StatusCode != 200 || len(page) == 0 || bytes.Contains(page, []byte("template error")) {
			t.Errorf("GET %s: status %d, %d bytes", path, resp.StatusCode, len(page))
		}
		// Pages link the stylesheet and scripts by version, so browsers can keep them.
		if path == "/browse" && !bytes.Contains(page, []byte("/static/app.css?v="+assetVersion)) {
			t.Errorf("GET %s: stylesheet is not linked by version", path)
		}
		// Pages must be self-contained: nothing loaded from another host, enforced by CSP.
		if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
			if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "font-src 'self'") {
				t.Errorf("GET %s: missing content security policy (%q)", path, csp)
			}
			if m := externalAsset.Find(page); m != nil {
				t.Errorf("GET %s: loads an external asset: %s", path, m)
			}
		}
	}

	// Versioned static files are cached for good and, like pages, sent compressed.
	for query, wantCache := range map[string]string{"?v=" + assetVersion: "immutable", "": "no-cache", "?v=stale": "no-cache"} {
		req, _ := http.NewRequest("GET", a.url+"/static/app.css"+query, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, wantCache) {
			t.Errorf("app.css%s: Cache-Control %q, want %s", query, cc, wantCache)
		}
		if resp.Header.Get("Content-Encoding") != "gzip" {
			t.Errorf("app.css%s: not compressed", query)
		}
	}

	// A local copy can be removed: the article goes back to what the feed sent, and
	// the feed's "keep local copies" setting does not fetch it again — asking does.
	var bare store.Entry
	if resp := a.call("DELETE", fmt.Sprintf("/api/v1/entries/%d/preserve", newID), nil, &bare); resp.StatusCode != 200 ||
		bare.Preserved || bare.PreservedContent != nil || strings.HasPrefix(bare.Image, "/assets/") {
		t.Fatalf("remove local copy: status %d, entry %+v", resp.StatusCode, bare)
	}
	a.call("POST", "/api/v1/feeds/1/refresh", nil, nil)
	a.call("GET", fmt.Sprintf("/api/v1/entries/%d", newID), nil, &bare)
	if bare.Preserved || bare.PreserveError != "" {
		t.Fatalf("a removed local copy came back with the next refresh: %+v", bare)
	}
	if resp := a.call("DELETE", "/api/v1/entries/999/preserve", nil, nil); resp.StatusCode != 404 {
		t.Fatalf("remove local copy of a missing entry: got %d, want 404", resp.StatusCode)
	}
	a.call("POST", fmt.Sprintf("/api/v1/entries/%d/preserve", newID), nil, nil)
	a.waitPreserved(newID)

	// Deleting the feed removes its articles and their images.
	if resp := a.call("DELETE", "/api/v1/feeds/1", nil, nil); resp.StatusCode != 204 {
		t.Fatalf("delete feed: %d", resp.StatusCode)
	}
	req, _ = http.NewRequest("GET", a.url+"/assets/"+sha, nil)
	req.Header.Set("Authorization", "Bearer secret")
	if gone, _ := http.DefaultClient.Do(req); gone.StatusCode != 404 {
		t.Fatalf("asset after feed delete: got %d, want 404", gone.StatusCode)
	}
}

func TestOPMLRoundTrip(t *testing.T) {
	a := newApp(t)
	doc := `<opml version="2.0"><body><outline text="News"><outline text="A" xmlUrl="http://127.0.0.1:1/a.xml"/></outline>
<outline text="B" xmlUrl="http://127.0.0.1:1/b.xml"/></body></opml>`
	req, _ := http.NewRequest("POST", a.url+"/api/v1/import/opml", strings.NewReader(doc))
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("import: %v %v", resp, err)
	}
	var feeds []store.Feed
	a.call("GET", "/api/v1/feeds", nil, &feeds)
	if len(feeds) != 2 || feeds[0].Category != "News" || feeds[1].Category != "" {
		t.Fatalf("imported feeds: %+v", feeds)
	}
	// Named by the file from the start.
	if feeds[0].Title != "A" || feeds[1].Title != "B" {
		t.Fatalf("imported feeds are titled %q and %q, want A and B", feeds[0].Title, feeds[1].Title)
	}
	out, _ := io.ReadAll(a.call("GET", "/api/v1/export/opml", nil, nil).Body)
	var parsed opml
	if err := xml.Unmarshal(out, &parsed); err != nil || len(parsed.Body) != 2 {
		t.Fatalf("exported OPML: %v\n%s", err, out)
	}
}

// externalAsset matches a stylesheet, script or font pulled from another host.
var externalAsset = regexp.MustCompile(`<(?:link|script)[^>]+(?:href|src)="(?:https?:)?//[^"]*"|@import|url\((?:https?:)?//`)

// checkEPUB verifies the container layout and that every XML part is well-formed.
func checkEPUB(t *testing.T, data []byte) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("epub is not a zip: %v", err)
	}
	if zr.File[0].Name != "mimetype" || zr.File[0].Method != zip.Store {
		t.Fatal("epub: mimetype must be the first entry and stored uncompressed")
	}
	images, chapters := 0, 0
	for _, f := range zr.File {
		rc, _ := f.Open()
		body, _ := io.ReadAll(rc)
		rc.Close()
		switch {
		case strings.HasPrefix(f.Name, "OEBPS/img/"):
			images++
		case strings.HasSuffix(f.Name, ".xhtml"), strings.HasSuffix(f.Name, ".opf"), strings.HasSuffix(f.Name, ".xml"):
			dec := xml.NewDecoder(bytes.NewReader(body))
			for {
				if _, err := dec.Token(); err == io.EOF {
					break
				} else if err != nil {
					t.Fatalf("epub: %s is not well-formed XML: %v\n%s", f.Name, err, body)
				}
			}
			if strings.HasPrefix(f.Name, "OEBPS/ch") {
				chapters++
				if !bytes.Contains(body, []byte(`src="img/`)) || bytes.Contains(body, []byte("A greeting.")) {
					t.Fatalf("epub chapter lacks embedded image or carries the AI summary:\n%s", body)
				}
			}
		}
	}
	if images != 1 || chapters != 1 {
		t.Fatalf("epub: %d images and %d chapters, want 1 and 1", images, chapters)
	}
}

// Only addresses that are a feed, or lead to one, can be subscribed to.
func TestAddingFeedsIsValidated(t *testing.T) {
	a, site := newApp(t), origin(t)
	post := func(address string) (*http.Response, store.Feed) {
		var feed store.Feed
		resp := a.call("POST", "/api/v1/feeds", map[string]any{"url": address, "keep_days": 0, "unread": "all"}, &feed)
		return resp, feed
	}

	// A site with pages but no feed anywhere.
	bare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, "<html><body>No feed here</body></html>")
	}))
	t.Cleanup(bare.Close)

	for _, bad := range []string{site.URL + "/missing.xml", bare.URL + "/", "http://127.0.0.1:1/feed.xml"} {
		if resp, _ := post(bad); resp.StatusCode != http.StatusUnprocessableEntity {
			t.Errorf("adding %s: got %d, want 422", bad, resp.StatusCode)
		}
	}
	var feeds []store.Feed
	a.call("GET", "/api/v1/feeds", nil, &feeds)
	if len(feeds) != 0 {
		t.Fatalf("rejected addresses left %d feeds behind", len(feeds))
	}

	// A site's home page leads to its feed.
	resp, feed := post(site.URL + "/")
	if resp.StatusCode != http.StatusCreated || feed.URL != site.URL+"/feed.xml" || feed.Total != 2 {
		t.Fatalf("adding the home page: status %d, feed %+v", resp.StatusCode, feed)
	}
	if feed.Broken || feed.FailCount != 0 || feed.LastOKAt == nil {
		t.Errorf("a new feed should be healthy: %+v", feed)
	}
	// Its articles are a line in the feed and a page of text on the site.
	if !feed.TeaserOnly {
		t.Error("a feed of one-line excerpts should be recognised as teaser-only")
	}
	// An address that has moved for good is saved as the new one, which is already here.
	if resp, moved := post(site.URL + "/moved.xml"); resp.StatusCode != http.StatusOK || moved.ID != feed.ID {
		t.Errorf("adding a moved address: status %d, feed %d, want the existing feed %d", resp.StatusCode, moved.ID, feed.ID)
	}
	// Correcting an address is checked the same way.
	if resp := a.call("PATCH", fmt.Sprintf("/api/v1/feeds/%d", feed.ID), map[string]any{"url": bare.URL + "/"}, nil); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("changing to an address without a feed: got %d, want 422", resp.StatusCode)
	}
}

// A hidden article is in no list and no count until it is shown again, which
// brings it back exactly as it was.
func TestHidingEntries(t *testing.T) {
	a, site := newApp(t), origin(t)
	var feed store.Feed
	a.call("POST", "/api/v1/feeds", map[string]any{"url": site.URL + "/feed.xml", "keep_days": 0, "unread": "all"}, &feed)
	var list struct{ Entries []store.Entry }
	a.call("GET", "/api/v1/entries", nil, &list)
	if len(list.Entries) != 2 {
		t.Fatalf("%d entries, want 2", len(list.Entries))
	}
	id := list.Entries[0].ID
	var rl store.Readlist
	a.call("POST", "/api/v1/readlists", map[string]any{"name": "Keep"}, &rl)
	a.call("PUT", fmt.Sprintf("/api/v1/readlists/%d/entries/%d", rl.ID, id), nil, nil)
	a.call("PATCH", fmt.Sprintf("/api/v1/entries/%d", id), map[string]any{"starred": true}, nil)

	var e store.Entry
	a.call("PATCH", fmt.Sprintf("/api/v1/entries/%d", id), map[string]any{"hidden": true}, &e)
	if !e.Hidden {
		t.Fatal("entry is not hidden after PATCH")
	}
	for _, query := range []string{"", "?starred=true", fmt.Sprintf("?readlist_id=%d", rl.ID), "?q=Hello", "?read=false"} {
		a.call("GET", "/api/v1/entries"+query, nil, &list)
		for _, item := range list.Entries {
			if item.ID == id {
				t.Errorf("hidden entry is listed by /entries%s", query)
			}
		}
	}
	a.call("GET", fmt.Sprintf("/api/v1/feeds/%d", feed.ID), nil, &feed)
	a.call("GET", fmt.Sprintf("/api/v1/readlists/%d", rl.ID), nil, &rl)
	if feed.Total != 1 || feed.Unread != 1 || rl.Count != 0 {
		t.Errorf("counts with one entry hidden: feed total %d unread %d, readlist %d", feed.Total, feed.Unread, rl.Count)
	}
	a.call("GET", "/api/v1/entries?hidden=true", nil, &list)
	if len(list.Entries) != 1 || list.Entries[0].ID != id {
		t.Fatalf("hidden=true lists %d entries", len(list.Entries))
	}
	// A refresh must not bring it back as new.
	a.call("POST", fmt.Sprintf("/api/v1/feeds/%d/refresh", feed.ID), nil, &feed)
	if feed.Total != 1 {
		t.Errorf("after a refresh the feed shows %d articles, want 1", feed.Total)
	}

	a.call("PATCH", fmt.Sprintf("/api/v1/entries/%d", id), map[string]any{"hidden": false}, &e)
	a.call("GET", fmt.Sprintf("/api/v1/readlists/%d", rl.ID), nil, &rl)
	if e.Hidden || !e.Starred || !e.InReadlist || rl.Count != 1 {
		t.Errorf("after showing it again: hidden %v starred %v in readlist %v, readlist count %d", e.Hidden, e.Starred, e.InReadlist, rl.Count)
	}
}

// A new feed's older articles start out read unless asked otherwise, and the
// Unread list shows what arrived last first.
func TestBacklogAndArrivalOrder(t *testing.T) {
	a, site := newApp(t), origin(t)
	count := func(policy string) (total, unreadCount int) {
		body := map[string]any{"url": site.URL + "/feed.xml", "keep_days": 0}
		if policy != "" {
			body["unread"] = policy
		}
		var feed store.Feed
		if resp := a.call("POST", "/api/v1/feeds", body, &feed); resp.StatusCode != http.StatusCreated {
			t.Fatalf("add feed with unread=%q: %d", policy, resp.StatusCode)
		}
		defer a.call("DELETE", fmt.Sprintf("/api/v1/feeds/%d", feed.ID), nil, nil)
		return feed.Total, feed.Unread
	}
	// With only two articles every policy but "none" keeps both; the store test covers the cut-offs.
	for policy, want := range map[string]int{"": 2, "recent": 2, "latest": 2, "all": 2, "none": 0} {
		if total, got := count(policy); total != 2 || got != want {
			t.Errorf("unread=%q: %d of %d unread, want %d of 2", policy, got, total, want)
		}
	}
	if resp := a.call("POST", "/api/v1/feeds", map[string]any{"url": site.URL + "/feed.xml", "unread": "some"}, nil); resp.StatusCode != 400 {
		t.Errorf("unknown unread policy: got %d, want 400", resp.StatusCode)
	}

	// Arrival order pages through everything exactly once.
	var feed store.Feed
	a.call("POST", "/api/v1/feeds", map[string]any{"url": site.URL + "/feed.xml", "keep_days": 0, "unread": "all"}, &feed)
	var page struct {
		Entries []store.Entry
		Next    string
	}
	a.call("GET", "/api/v1/entries?order=arrival&limit=1", nil, &page)
	if len(page.Entries) != 1 || page.Next == "" {
		t.Fatalf("first page in arrival order: %d entries, next %q", len(page.Entries), page.Next)
	}
	first := page.Entries[0].ID
	a.call("GET", "/api/v1/entries?order=arrival&limit=1&before="+url.QueryEscape(page.Next), nil, &page)
	if len(page.Entries) != 1 || page.Entries[0].ID == first {
		t.Fatalf("second page in arrival order repeats or is empty: %+v", page.Entries)
	}
}

func TestSavingAnArticle(t *testing.T) {
	a, site := newApp(t), origin(t)

	// A subscription first, so the saved articles are not simply the only feed.
	a.call("POST", "/api/v1/feeds", map[string]any{"url": site.URL + "/feed.xml"}, nil)

	var saved struct {
		Created bool        `json:"created"`
		Entry   store.Entry `json:"entry"`
	}
	resp := a.call("POST", "/api/v1/articles", map[string]any{"url": site.URL + "/hello?utm_source=share#top"}, &saved)
	e := saved.Entry
	if resp.StatusCode != http.StatusCreated || !saved.Created || e.Title != "Hello" || !e.Saved || e.Read ||
		e.URL != site.URL+"/hello" || e.FeedTitle != "127.0.0.1" || e.TextLength < 1000 {
		t.Fatalf("save article: status %d, %+v", resp.StatusCode, saved)
	}
	// Its images are brought in like any local copy, without reading the page again.
	kept := a.waitPreserved(e.ID)
	if kept.PreservedContent == nil || !strings.Contains(*kept.PreservedContent, `src="/assets/`) {
		t.Fatalf("saved article kept no local image: %+v", kept.PreservedContent)
	}

	// A page that hides most of what it sends is saved whole.
	var metered struct {
		Entry store.Entry `json:"entry"`
	}
	a.call("POST", "/api/v1/articles", map[string]any{"url": site.URL + "/metered"}, &metered)
	a.call("GET", fmt.Sprintf("/api/v1/entries/%d", metered.Entry.ID), nil, &metered.Entry)
	if !strings.Contains(metered.Entry.Content, "The very last sentence.") {
		t.Fatalf("hidden part of the article was not saved: %d characters", metered.Entry.TextLength)
	}

	// The same address, however it was shared, is the same article.
	resp = a.call("POST", "/api/v1/articles", map[string]any{"url": site.URL + "/hello?fbclid=abc"}, &saved)
	if resp.StatusCode != http.StatusOK || saved.Created || saved.Entry.ID != e.ID {
		t.Fatalf("save again: status %d, %+v", resp.StatusCode, saved)
	}

	// A page with nothing to read, and one that is not there, save nothing and say why.
	var problem map[string]string
	if resp = a.call("POST", "/api/v1/articles", map[string]any{"url": site.URL + "/"}, &problem); resp.StatusCode != http.StatusUnprocessableEntity ||
		!strings.Contains(problem["error"], "No article text") {
		t.Fatalf("save a page without an article: status %d, %v", resp.StatusCode, problem)
	}
	if resp = a.call("POST", "/api/v1/articles", map[string]any{"url": site.URL + "/missing"}, &problem); resp.StatusCode != http.StatusUnprocessableEntity ||
		!strings.Contains(problem["error"], "HTTP 404") {
		t.Fatalf("save a missing page: status %d, %v", resp.StatusCode, problem)
	}

	// The saved articles are a feed of their own kind: listed, but not a subscription.
	var feeds []store.Feed
	a.call("GET", "/api/v1/feeds", nil, &feeds)
	var home *store.Feed
	for i := range feeds {
		if feeds[i].Saved {
			home = &feeds[i]
		}
	}
	if len(feeds) != 2 || home == nil || home.Total != 2 || home.Unread != 2 || home.KeepDays != 0 {
		t.Fatalf("feeds after saving: %+v", feeds)
	}
	if resp = a.call("DELETE", fmt.Sprintf("/api/v1/feeds/%d", home.ID), nil, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unsubscribing from saved articles: got %d, want 400", resp.StatusCode)
	}
	if resp = a.call("POST", fmt.Sprintf("/api/v1/feeds/%d/refresh", home.ID), nil, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("refreshing saved articles: got %d, want 400", resp.StatusCode)
	}
	resp = a.call("GET", "/api/v1/export/opml", nil, nil)
	if body, _ := io.ReadAll(resp.Body); strings.Contains(string(body), "readroom:saved") {
		t.Fatalf("OPML export lists the saved articles as a feed: %s", body)
	}

	// Their page lists what was saved, read or not, the last saved first.
	read := true
	a.call("PATCH", fmt.Sprintf("/api/v1/entries/%d", metered.Entry.ID), map[string]any{"read": read}, nil)
	req0, _ := http.NewRequest("GET", fmt.Sprintf("%s/?feed_id=%d", a.url, home.ID), nil)
	req0.Header.Set("Authorization", "Bearer secret")
	listed, err := http.DefaultClient.Do(req0)
	if err != nil {
		t.Fatal(err)
	}
	html, _ := io.ReadAll(listed.Body)
	listed.Body.Close()
	first, second := strings.Index(string(html), ">Metered<"), strings.Index(string(html), ">Hello<")
	if first < 0 || second < 0 || first > second {
		t.Fatalf("saved list: Metered at %d, Hello at %d; want both, the later save first", first, second)
	}

	// Sharing a page from another app lands on the saved list with its address ready to save.
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest("GET", a.url+"/save?title=Hello&text="+url.QueryEscape("Read this: https://example.com/a?b=1"), nil)
	req.Header.Set("Authorization", "Bearer secret")
	shared, err := noFollow.Do(req)
	want := fmt.Sprintf("/?feed_id=%d&save=%s", home.ID, url.QueryEscape("https://example.com/a?b=1"))
	if err != nil || shared.StatusCode != http.StatusSeeOther || shared.Header.Get("Location") != want {
		t.Fatalf("share target: %v, status %d to %q, want %q", err, shared.StatusCode, shared.Header.Get("Location"), want)
	}
}

func TestReadingPosition(t *testing.T) {
	a, site := newApp(t), origin(t)
	a.call("POST", "/api/v1/feeds", map[string]any{"url": site.URL + "/feed.xml", "keep_days": 0, "unread": "all"}, nil)

	// A reader reports how far it got; that is what another device is offered.
	var e store.Entry
	a.call("PATCH", "/api/v1/entries/1", map[string]any{"position": 0.42}, &e)
	if e.Position != 0.42 || e.PositionAt == nil || !e.Reading() {
		t.Fatalf("position after reporting: %+v", e)
	}
	if resp := a.call("PATCH", "/api/v1/entries/1", map[string]any{"position": 1.5}, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("position out of range: got %d, want 400", resp.StatusCode)
	}
	var list struct {
		Entries []store.Entry `json:"entries"`
	}
	a.call("GET", "/api/v1/entries?reading=true", nil, &list)
	if len(list.Entries) != 1 || list.Entries[0].ID != 1 {
		t.Fatalf("articles being read: %+v", list.Entries)
	}
	page := func(path string) string {
		req, _ := http.NewRequest("GET", a.url+path, nil)
		req.Header.Set("Authorization", "Bearer secret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}
	if html := page("/"); !strings.Contains(html, "Continue reading") || !strings.Contains(html, "42% read") {
		t.Fatal("Home does not offer the half-read article")
	}
	if html := page("/entries/1"); !strings.Contains(html, `data-position="0.42"`) || !strings.Contains(html, "You stopped reading at 42%") {
		t.Fatal("the article does not offer to go on from 42%")
	}

	// Read to the end, it is no longer something to go back to.
	a.call("PATCH", "/api/v1/entries/1", map[string]any{"position": 1}, &e)
	a.call("GET", "/api/v1/entries?reading=true", nil, &list)
	if e.Reading() || len(list.Entries) != 0 || strings.Contains(page("/"), "Continue reading") {
		t.Fatalf("a finished article is still offered: %+v", e)
	}
}

func TestPrintedArticle(t *testing.T) {
	if got := printName(&store.Entry{FeedTitle: "onet.pl", Title: `Polski profesor pracuje z twórcami AI w USA. Mówi, czego ludzie nie dostrzegają. "Świat zmieni się nie do poznania"`}); got != "onet.pl - Polski profesor pracuje z twórcami AI w USA" {
		t.Fatalf("print name of a long headline: %q", got)
	}
	if got := printName(&store.Entry{FeedTitle: "Blog", Title: "A headline of one sentence that simply goes on and on without ever reaching a full stop"}); len(got) > 70 || strings.HasSuffix(got, " ") {
		t.Fatalf("print name of an endless headline: %q", got)
	}
	code := string(qrSVG("https://example.com/an/article"))
	if !strings.HasPrefix(code, "<svg") || !strings.Contains(code, `<path fill="#000" d="M`) {
		t.Fatalf("QR code is not a drawn SVG: %.80s", code)
	}
}

func TestPeriodFilter(t *testing.T) {
	now := time.Date(2026, 11, 26, 15, 30, 0, 0, time.Local)
	midnight := time.Date(2026, 11, 26, 0, 0, 0, 0, time.Local)
	for period, want := range map[string]time.Time{
		"today": midnight, "week": now.AddDate(0, 0, -7), "month": now.AddDate(0, -1, 0),
	} {
		if got := periodStart(period, now); got != want.UTC().Format(store.TimeFormat) {
			t.Errorf("periodStart(%q) = %s, want %s", period, got, want.UTC().Format(store.TimeFormat))
		}
	}
	if got := periodStart("year", now); got != "" {
		t.Errorf("an unknown period starts at %q, want no limit", got)
	}

	// One article published an hour ago beside one from last year.
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Dates</title>
<item><title>Fresh post</title><link>http://%[1]s/fresh</link><guid>fresh</guid><pubDate>%[2]s</pubDate><description>New.</description></item>
<item><title>Stale post</title><link>http://%[1]s/stale</link><guid>stale</guid><pubDate>%[3]s</pubDate><description>Old.</description></item>
</channel></rss>`, r.Host, time.Now().Add(-time.Hour).UTC().Format(time.RFC1123), time.Now().AddDate(-1, 0, 0).UTC().Format(time.RFC1123))
	}))
	defer site.Close()
	a := newApp(t)
	if resp := a.call("POST", "/api/v1/feeds", map[string]any{"url": site.URL, "keep_days": 0, "unread": "all"}, nil); resp.StatusCode != http.StatusCreated {
		t.Fatalf("add feed: %d", resp.StatusCode)
	}
	var page struct{ Entries []store.Entry }
	a.call("GET", "/api/v1/entries", nil, &page)
	if len(page.Entries) != 2 {
		t.Fatalf("any time: %d entries, want 2", len(page.Entries))
	}
	for _, period := range []string{"week", "month"} {
		a.call("GET", "/api/v1/entries?period="+period, nil, &page)
		if len(page.Entries) != 1 || page.Entries[0].Title != "Fresh post" {
			t.Errorf("period=%s: got %+v, want only the fresh post", period, page.Entries)
		}
	}

	// The page offers the period, counts its tabs within it and keeps it in their links.
	resp := a.call("GET", "/?view=all&period=month", nil, nil)
	body, _ := io.ReadAll(resp.Body)
	html := string(body)
	for _, want := range []string{`<option value="month" selected>`, `period=month&amp;view=unread" role="tab" class="">Unread<b>1</b>`, "Fresh post"} {
		if !strings.Contains(html, want) {
			t.Errorf("the page for the last month lacks %q", want)
		}
	}
	if strings.Contains(html, "Stale post") || strings.Contains(html, "mark-all-read") {
		t.Error("the page for the last month lists the old post or offers to mark everything read")
	}
}

func TestImportKeepsRenames(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Own Title</title></channel></rss>`)
	}))
	defer site.Close()
	a := newApp(t)
	doc := fmt.Sprintf(`<opml version="2.0"><body><outline text="Own Title" title="Own Title" xmlUrl="%[1]s/a.xml"/>
<outline text="My name for it" title="My name for it" xmlUrl="%[1]s/b.xml"/></body></opml>`, site.URL)
	req, _ := http.NewRequest("POST", a.url+"/api/v1/import/opml", strings.NewReader(doc))
	req.Header.Set("Authorization", "Bearer secret")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 200 {
		t.Fatalf("import: %v %v", resp, err)
	}
	var feeds []store.Feed
	for i := 0; i < 100; i++ {
		a.call("GET", "/api/v1/feeds", nil, &feeds)
		if len(feeds) == 2 && feeds[0].LastOKAt != nil && feeds[1].LastOKAt != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	byURL := map[string]store.Feed{}
	for _, f := range feeds {
		byURL[strings.TrimPrefix(f.URL, site.URL)] = f
	}
	// A rename survives; a name that was only the feed's own title is not kept as one.
	if f := byURL["/b.xml"]; f.Title != "My name for it" || f.CustomTitle != "My name for it" || f.FeedTitle != "Own Title" {
		t.Errorf("renamed feed after its first fetch: %+v", f)
	}
	if f := byURL["/a.xml"]; f.Title != "Own Title" || f.CustomTitle != "" {
		t.Errorf("feed imported under its own title: title %q, custom %q", f.Title, f.CustomTitle)
	}
}

func TestOPMLCarriesFeedSettings(t *testing.T) {
	post := func(a *app, doc string) {
		t.Helper()
		req, _ := http.NewRequest("POST", a.url+"/api/v1/import/opml", strings.NewReader(doc))
		req.Header.Set("Authorization", "Bearer secret")
		if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 200 {
			t.Fatalf("import: %v %v", resp, err)
		}
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Any</title></channel></rss>`)
	}))
	defer site.Close()
	// One feed with every setting away from its default, one left alone.
	from := newApp(t)
	from.call("POST", "/api/v1/feeds", map[string]any{"url": site.URL+"/set.xml", "category": "News", "ai_summary": false,
		"ai_cleanup": true, "preserve": true, "preserve_since": "2026-03-01", "keep_days": 0}, nil)
	from.call("POST", "/api/v1/feeds", map[string]any{"url": site.URL+"/plain.xml"}, nil)
	exported, _ := io.ReadAll(from.call("GET", "/api/v1/export/opml", nil, nil).Body)
	for _, want := range []string{`xmlns:readroom="` + opmlNS + `"`, `readroom:aiSummary="false"`, `readroom:preserveSince="2026-03-01T00:00:00Z"`, `readroom:keepDays="0"`} {
		if !strings.Contains(string(exported), want) {
			t.Fatalf("export lacks %s:\n%s", want, exported)
		}
	}

	to := newApp(t)
	post(to, string(exported))
	// From elsewhere: no settings, settings that make no sense, and an undeclared prefix.
	post(to, fmt.Sprintf(`<opml version="2.0"><body><outline text="Bare" xmlUrl="%[1]s/bare.xml"/>
<outline text="Odd" xmlUrl="%[1]s/odd.xml" readroom:aiSummary="perhaps" readroom:keepDays="-4" readroom:aiCleanup="true" aiSummary="false"/></body></opml>`, site.URL))
	var feeds []store.Feed
	to.call("GET", "/api/v1/feeds", nil, &feeds)
	got := map[string]store.Feed{}
	for _, f := range feeds {
		got[strings.TrimPrefix(f.URL, site.URL+"/")] = f
	}
	if f := got["set.xml"]; f.AISummary || !f.AICleanup || !f.Preserve || f.PreserveSince == nil || *f.PreserveSince != "2026-03-01T00:00:00Z" || f.KeepDays != 0 || f.Category != "News" {
		t.Errorf("settings did not survive the round trip: %+v", f)
	}
	for _, name := range []string{"plain.xml", "bare.xml"} {
		if f := got[name]; !f.AISummary || f.AICleanup || f.Preserve || f.PreserveSince != nil || f.KeepDays != store.DefaultKeepDays {
			t.Errorf("%s should have the defaults: %+v", name, f)
		}
	}
	if f := got["odd.xml"]; !f.AISummary || !f.AICleanup || f.KeepDays != store.DefaultKeepDays {
		t.Errorf("odd.xml should take only the setting that makes sense: %+v", f)
	}
}

func TestResetDatabase(t *testing.T) {
	a, site := newApp(t), origin(t)
	var feed store.Feed
	a.call("POST", "/api/v1/feeds", map[string]any{"url": site.URL + "/feed.xml", "unread": "all"}, &feed)
	a.call("POST", "/api/v1/readlists", map[string]any{"name": "Later"}, nil)
	a.call("POST", "/api/v1/articles", map[string]any{"url": site.URL + "/hello"}, nil)

	// Not without saying so.
	for _, body := range []any{nil, map[string]any{}, map[string]any{"confirm": "yes"}} {
		if resp := a.call("POST", "/api/v1/reset", body, nil); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("reset with %v: got %d, want 400", body, resp.StatusCode)
		}
	}
	var feeds []store.Feed
	if a.call("GET", "/api/v1/feeds", nil, &feeds); len(feeds) == 0 {
		t.Fatal("a refused reset deleted the feeds")
	}

	if resp := a.call("POST", "/api/v1/reset", map[string]any{"confirm": "reset"}, nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("reset: got %d, want 204", resp.StatusCode)
	}
	var page struct{ Entries []store.Entry }
	var lists []store.Readlist
	a.call("GET", "/api/v1/entries", nil, &page)
	a.call("GET", "/api/v1/readlists", nil, &lists)
	a.call("GET", "/api/v1/feeds", nil, &feeds)
	for _, f := range feeds {
		if !f.Saved {
			t.Errorf("feed %q survived the reset", f.URL)
		}
	}
	if len(page.Entries) != 0 || len(lists) != 0 {
		t.Errorf("after the reset: %d entries and %d readlists, want none", len(page.Entries), len(lists))
	}
	// And it works like a fresh installation: pages render, a feed can be added again.
	if resp := a.call("GET", "/feeds", nil, nil); resp.StatusCode != http.StatusOK {
		t.Errorf("Manage feeds after the reset: %d", resp.StatusCode)
	}
	if resp := a.call("POST", "/api/v1/feeds", map[string]any{"url": site.URL + "/feed.xml"}, &feed); resp.StatusCode != http.StatusCreated || feed.Total != 2 {
		t.Errorf("subscribing again after the reset: %d, %d articles", resp.StatusCode, feed.Total)
	}
}

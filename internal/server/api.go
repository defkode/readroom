package server

import (
	"context"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"readroom/internal/export"
	"readroom/internal/fetch"
	"readroom/internal/htmlx"
	"readroom/internal/store"
)

// --- feeds ------------------------------------------------------------------

func (s *Server) apiFeeds(w http.ResponseWriter, r *http.Request) {
	feeds, err := s.Store.Feeds(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, feeds)
}

func (s *Server) apiFeed(w http.ResponseWriter, r *http.Request) {
	feed, err := s.Store.Feed(r.Context(), pathID(r, "id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, feed)
}

func validFeedURL(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw != "" && !strings.Contains(raw, "://") {
		raw = "https://" + raw // "example.com/blog" is how people give an address
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	return raw, true
}

// addFeedError says in plain words why an address cannot be subscribed to.
func addFeedError(err error) string {
	var status *fetch.StatusError
	switch {
	case errors.Is(err, fetch.ErrNoFeed):
		return "No feed found at that address or linked from it."
	case errors.As(err, &status):
		return fmt.Sprintf("That address answered with an error (HTTP %d).", status.Code)
	}
	return "Could not reach that address: " + err.Error()
}

func (s *Server) apiCreateFeed(w http.ResponseWriter, r *http.Request) {
	var in struct {
		URL           string `json:"url"`
		Title         string `json:"title"`
		Category      string `json:"category"`
		Preserve      bool   `json:"preserve"`
		PreserveSince string `json:"preserve_since"`
		AISummary     *bool  `json:"ai_summary"` // on unless the request turns it off
		AICleanup     bool   `json:"ai_cleanup"` // off unless the request turns it on
		KeepDays      *int   `json:"keep_days"`
		Unread        string `json:"unread"` // how much of the backlog starts unread: recent (default), latest, all, none
	}
	if !readJSON(w, r, &in) {
		return
	}
	switch in.Unread {
	case "":
		in.Unread = store.UnreadRecent
	case store.UnreadRecent, store.UnreadLatest, store.UnreadAll, store.UnreadNone:
	default:
		writeError(w, http.StatusBadRequest, "unread must be recent, latest, all or none")
		return
	}
	keep := store.DefaultKeepDays
	if in.KeepDays != nil {
		if keep = *in.KeepDays; !validKeepDays(keep) {
			writeError(w, http.StatusBadRequest, keepDaysRule)
			return
		}
	}
	feedURL, ok := validFeedURL(in.URL)
	if !ok {
		writeError(w, http.StatusBadRequest, "url must be an http(s) feed URL")
		return
	}
	since, err := parseSince(in.PreserveSince)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Nothing is saved until the address proves to be a feed, or to lead to one.
	feedURL, err = s.Fetcher.Probe(r.Context(), feedURL)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, addFeedError(err))
		return
	}
	feed, created, err := s.Store.CreateFeed(r.Context(), &store.Feed{
		URL: feedURL, CustomTitle: strings.TrimSpace(in.Title), Category: strings.TrimSpace(in.Category),
		Preserve: in.Preserve, PreserveSince: since, AISummary: in.AISummary == nil || *in.AISummary, AICleanup: in.AICleanup, KeepDays: keep, InitialUnread: in.Unread,
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	if !created {
		writeJSON(w, http.StatusOK, feed)
		return
	}
	// Fetch right away so the caller sees a title and entries (or the error).
	s.Fetcher.Refresh(r.Context(), feed)
	if fresh, err := s.Store.Feed(r.Context(), feed.ID); err == nil {
		feed = fresh
	}
	writeJSON(w, http.StatusCreated, feed)
}

func (s *Server) apiUpdateFeed(w http.ResponseWriter, r *http.Request) {
	// Only the fields present are changed; a field the API does not know is an error.
	var in struct {
		URL           *string         `json:"url"`
		Title         *string         `json:"title"`
		Category      *string         `json:"category"`
		Preserve      *bool           `json:"preserve"`
		PreserveSince json.RawMessage `json:"preserve_since"` // absent, null (no date) or a date
		AISummary     *bool           `json:"ai_summary"`
		AICleanup     *bool           `json:"ai_cleanup"`
		KeepDays      *int            `json:"keep_days"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	id := pathID(r, "id")
	p := store.FeedPatch{Title: in.Title, Category: in.Category, Preserve: in.Preserve, AISummary: in.AISummary, AICleanup: in.AICleanup, KeepDays: in.KeepDays}
	if current, err := s.Store.Feed(r.Context(), id); err == nil && current.Saved && in.URL != nil && *in.URL != current.URL {
		writeError(w, http.StatusBadRequest, "saved articles have no feed address to change")
		return
	}
	if in.URL != nil {
		u, ok := validFeedURL(*in.URL)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid value for url")
			return
		}
		// A corrected address is checked like a new one, and may be a page that leads to the feed.
		if current, err := s.Store.Feed(r.Context(), id); err == nil && current.URL != u {
			if u, err = s.Fetcher.Probe(r.Context(), u); err != nil {
				writeError(w, http.StatusUnprocessableEntity, addFeedError(err))
				return
			}
		}
		p.URL = &u
	}
	if in.KeepDays != nil && !validKeepDays(*in.KeepDays) {
		writeError(w, http.StatusBadRequest, keepDaysRule)
		return
	}
	if in.PreserveSince != nil {
		var given, since *string
		err := json.Unmarshal(in.PreserveSince, &given)
		if err == nil && given != nil {
			since, err = parseSince(*given)
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid value for preserve_since: "+err.Error())
			return
		}
		p.PreserveSince = &since
	}
	if err := s.Store.UpdateFeed(r.Context(), id, p); err != nil {
		s.fail(w, err)
		return
	}
	if p.Preserve != nil || p.PreserveSince != nil || p.URL != nil {
		s.Fetcher.Kick() // new settings may make existing articles due for preservation
	}
	if p.KeepDays != nil {
		// A shorter period applies at once rather than at the next hourly sweep.
		if _, err := s.Store.PruneExpired(r.Context()); err != nil {
			s.fail(w, err)
			return
		}
	}
	s.apiFeed(w, r)
}

const keepDaysRule = "keep_days must be a number of days from 1 to 36500, or 0 to keep articles forever"

func validKeepDays(n int) bool { return n >= 0 && n <= 36500 }

func (s *Server) apiDeleteFeed(w http.ResponseWriter, r *http.Request) {
	if feed, err := s.Store.Feed(r.Context(), pathID(r, "id")); err == nil && feed.Saved {
		writeError(w, http.StatusBadRequest, "saved articles are not a subscription; hide the ones you no longer want")
		return
	}
	if err := s.Store.DeleteFeed(r.Context(), pathID(r, "id")); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) apiRefreshFeed(w http.ResponseWriter, r *http.Request) {
	feed, err := s.Store.Feed(r.Context(), pathID(r, "id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	if feed.Saved {
		writeError(w, http.StatusBadRequest, "saved articles are not fetched from a feed")
		return
	}
	// Force a full fetch rather than a conditional one.
	feed.ETag, feed.LastModified = "", ""
	if err := s.Fetcher.Refresh(r.Context(), feed); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	s.apiFeed(w, r)
}

func (s *Server) apiCategories(w http.ResponseWriter, r *http.Request) {
	cats, err := s.Store.Categories(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cats)
}

// --- saved articles -----------------------------------------------------------

// trackers are query parameters that say where a link was clicked, not which
// page it leads to; without them the same article is recognised when saved again.
var trackers = regexp.MustCompile(`^(utm_.*|fbclid|gclid|igshid|mc_cid|mc_eid)$`)

func articleURL(raw string) (string, bool) {
	raw, ok := validFeedURL(raw)
	if !ok {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	u.Fragment = ""
	if q := u.Query(); len(q) > 0 {
		for name := range q {
			if trackers.MatchString(strings.ToLower(name)) {
				q.Del(name)
			}
		}
		u.RawQuery = q.Encode()
	}
	return u.String(), true
}

// saveError says in plain words why a page could not be saved as an article.
func saveError(err error) string {
	var status *fetch.StatusError
	switch {
	case errors.Is(err, fetch.ErrNotReadable):
		return "No article text could be read from that page. It may need a sign-in, or be drawn by scripts."
	case errors.As(err, &status):
		return fmt.Sprintf("That address answered with an error (HTTP %d).", status.Code)
	}
	return "Could not reach that address: " + err.Error()
}

// apiSaveArticle saves the article at an address, which no feed needs to have
// brought. The page is read once, now; its images follow in the background. The
// same address saved again answers with the article already here.
func (s *Server) apiSaveArticle(w http.ResponseWriter, r *http.Request) {
	var in struct {
		URL string `json:"url"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	ctx := r.Context()
	pageURL, ok := articleURL(in.URL)
	if !ok {
		writeError(w, http.StatusBadRequest, "url must be the http(s) address of an article")
		return
	}
	feed, err := s.Store.SavedFeed(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	if e, err := s.Store.EntryByGUID(ctx, feed.ID, pageURL); err == nil {
		if e.Hidden {
			// Asked for again: it is wanted after all.
			shown := false
			s.Store.UpdateEntry(ctx, e.ID, store.EntryPatch{Hidden: &shown})
			e.Hidden = false
		}
		writeJSON(w, http.StatusOK, map[string]any{"created": false, "entry": e})
		return
	}
	item, err := s.Fetcher.Article(ctx, pageURL)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, saveError(err))
		return
	}
	if _, err := s.Store.AddEntries(ctx, feed.ID, []store.NewEntry{*item}); err != nil {
		s.fail(w, err)
		return
	}
	e, err := s.Store.EntryByGUID(ctx, feed.ID, pageURL)
	if err != nil {
		s.fail(w, err)
		return
	}
	// The text is here; the images are brought in like any other local copy.
	if err := s.Store.RequestPreserve(ctx, e.ID); err != nil {
		s.fail(w, err)
		return
	}
	s.Fetcher.Kick()
	writeJSON(w, http.StatusCreated, map[string]any{"created": true, "entry": e})
}

// --- entries ----------------------------------------------------------------

func boolParam(q url.Values, name string) *bool {
	switch strings.ToLower(q.Get(name)) {
	case "true", "1", "yes":
		v := true
		return &v
	case "false", "0", "no":
		v := false
		return &v
	}
	return nil
}

// entryFilter builds a filter from query parameters shared by the API and the web UI.
func entryFilter(q url.Values) store.EntryFilter {
	f := store.EntryFilter{
		Read: boolParam(q, "read"), Starred: boolParam(q, "starred"), Preserved: boolParam(q, "preserved"),
		Hidden: q.Get("hidden") == "true", InProgress: q.Get("reading") == "true",
		Query: q.Get("q"), Before: q.Get("before"), Oldest: q.Get("order") == "asc", ByArrival: q.Get("order") == "arrival",
	}
	f.Since = periodStart(q.Get("period"), time.Now())
	f.FeedID, _ = strconv.ParseInt(q.Get("feed_id"), 10, 64)
	f.ReadlistID, _ = strconv.ParseInt(q.Get("readlist_id"), 10, 64)
	f.Limit, _ = strconv.Atoi(q.Get("limit"))
	if q.Has("category") {
		c := q.Get("category")
		f.Category = &c
	}
	switch q.Get("summary") {
	case "missing":
		v := false
		f.HasSummary = &v
	case "present":
		v := true
		f.HasSummary = &v
	}
	return f
}

// periods are the spans of publication dates a list can be narrowed to, as the
// "period" parameter names them and as the web app offers them.
var periods = []struct{ Name, Label string }{{"today", "Today"}, {"week", "Last week"}, {"month", "Last month"}}

// periodStart is the time a period reaches back to, as timestamps are stored;
// empty for no period or one it does not know. Today begins at midnight on the
// server's clock, the one the dates in lists are shown by.
func periodStart(period string, now time.Time) string {
	now = now.Local()
	var from time.Time
	switch period {
	case "today":
		from = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	case "week":
		from = now.AddDate(0, 0, -7)
	case "month":
		from = now.AddDate(0, -1, 0)
	default:
		return ""
	}
	return from.UTC().Format(store.TimeFormat)
}

// cursor is where the next page starts: the last entry's place in the list's order.
func cursor(entries []*store.Entry, f store.EntryFilter) string {
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	if len(entries) < limit {
		return ""
	}
	last := entries[len(entries)-1]
	at := last.PublishedAt + "," + strconv.FormatInt(last.ID, 10)
	if f.ByArrival {
		at = last.CreatedAt + "," + at
	}
	return at
}

func (s *Server) apiEntries(w http.ResponseWriter, r *http.Request) {
	f := entryFilter(r.URL.Query())
	entries, err := s.Store.Entries(r.Context(), f)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "next": cursor(entries, f)})
}

func (s *Server) apiEntry(w http.ResponseWriter, r *http.Request) {
	e, err := s.Store.Entry(r.Context(), pathID(r, "id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, e)
}

func (s *Server) apiUpdateEntry(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Read         *bool    `json:"read"`
		Starred      *bool    `json:"starred"`
		Hidden       *bool    `json:"hidden"`
		Summary      *string  `json:"summary"`
		SummaryModel *string  `json:"summary_model"`
		Position     *float64 `json:"position"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.Position != nil && !(*in.Position >= 0 && *in.Position <= 1) {
		writeError(w, http.StatusBadRequest, "position must be a number from 0 (not begun) to 1 (finished)")
		return
	}
	id := pathID(r, "id")
	if _, err := s.Store.Entry(r.Context(), id); err != nil {
		s.fail(w, err)
		return
	}
	if err := s.Store.UpdateEntry(r.Context(), id, store.EntryPatch{
		Read: in.Read, Starred: in.Starred, Hidden: in.Hidden, Summary: in.Summary, SummaryModel: in.SummaryModel, Position: in.Position,
	}); err != nil {
		s.fail(w, err)
		return
	}
	s.apiEntry(w, r)
}

// apiMarkRead marks unread entries as read: all of them, or those of a feed or
// category, optionally only one entry and everything older ("through"). It
// returns the ids it changed so the change can be undone with mark-unread.
func (s *Server) apiMarkRead(w http.ResponseWriter, r *http.Request) {
	var in struct {
		FeedID   int64   `json:"feed_id"`
		Category *string `json:"category"`
		Through  int64   `json:"through"`
		Order    string  `json:"order"` // "arrival" when the list "through" was picked from is in arrival order
	}
	if r.ContentLength != 0 && !readJSON(w, r, &in) {
		return
	}
	if in.Through != 0 {
		if _, err := s.Store.Entry(r.Context(), in.Through); err != nil {
			s.fail(w, err)
			return
		}
	}
	ids, err := s.Store.MarkRead(r.Context(), store.ReadScope{FeedID: in.FeedID, Category: in.Category, Through: in.Through, ByArrival: in.Order == "arrival"})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"marked": len(ids), "ids": ids})
}

func (s *Server) apiMarkUnread(w http.ResponseWriter, r *http.Request) {
	var in struct {
		IDs []int64 `json:"ids"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	n, err := s.Store.MarkUnread(r.Context(), in.IDs)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"marked": n})
}

func (s *Server) apiPreserveEntry(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.RequestPreserve(r.Context(), pathID(r, "id")); err != nil {
		s.fail(w, err)
		return
	}
	s.Fetcher.Kick()
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "queued"})
}

// apiUnpreserveEntry deletes the local copy of one article and returns the
// article as it is now.
func (s *Server) apiUnpreserveEntry(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	if err := s.Store.RemovePreserved(r.Context(), id); err != nil {
		s.fail(w, err)
		return
	}
	e, err := s.Store.Entry(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, e)
}

// --- AI summaries -----------------------------------------------------------

// pendingSummary is one unit of work for a summarising script or agent: all it
// needs to prompt a model, with no HTML to parse and no second request.
type pendingSummary struct {
	ID          int64  `json:"id"`
	FeedID      int64  `json:"feed_id"`
	FeedTitle   string `json:"feed_title"`
	Title       string `json:"title"`
	URL         string `json:"url"`
	PublishedAt string `json:"published_at"`
	TextLength  int    `json:"text_length"` // of the whole article, before truncation
	Text        string `json:"text"`        // plain text, at most max_chars characters
	Truncated   bool   `json:"truncated"`
}

func (s *Server) apiPendingSummaries(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 100 {
		limit = 10
	}
	maxChars, _ := strconv.Atoi(q.Get("max_chars"))
	if maxChars <= 0 {
		maxChars = 24000
	}
	feedID, _ := strconv.ParseInt(q.Get("feed_id"), 10, 64)
	var exclude []int64
	for _, part := range strings.Split(q.Get("exclude"), ",") {
		if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && len(exclude) < 500 {
			exclude = append(exclude, id)
		}
	}
	entries, total, err := s.Store.PendingSummaries(r.Context(), s.SummaryMinChars, feedID, exclude, limit)
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]pendingSummary, 0, len(entries))
	for _, e := range entries {
		text := []rune(htmlx.Text(htmlx.WithoutLinks(e.Body())))
		item := pendingSummary{ID: e.ID, FeedID: e.FeedID, FeedTitle: e.FeedTitle, Title: e.Title, URL: e.URL,
			PublishedAt: e.PublishedAt, TextLength: e.TextLength}
		if len(text) > maxChars {
			text, item.Truncated = text[:maxChars], true
		}
		item.Text = string(text)
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": out, "remaining": total, "min_chars": s.SummaryMinChars})
}

func (s *Server) apiSetSummary(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Summary string `json:"summary"`
		Model   string `json:"model"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Summary) == "" {
		writeError(w, http.StatusBadRequest, "summary is required; use DELETE to remove one")
		return
	}
	if err := s.Store.UpdateEntry(r.Context(), pathID(r, "id"),
		store.EntryPatch{Summary: &in.Summary, SummaryModel: &in.Model}); err != nil {
		s.fail(w, err)
		return
	}
	s.apiEntry(w, r)
}

// apiClearSummary removes a summary, which puts the entry back in the queue.
func (s *Server) apiClearSummary(w http.ResponseWriter, r *http.Request) {
	empty := ""
	if err := s.Store.UpdateEntry(r.Context(), pathID(r, "id"),
		store.EntryPatch{Summary: &empty, SummaryModel: &empty}); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

var unsafeName = regexp.MustCompile(`[^\p{L}\p{N} ._-]+`)

func fileName(title, ext string) string {
	name := strings.TrimSpace(unsafeName.ReplaceAllString(title, " "))
	name = strings.Join(strings.Fields(name), " ")
	if len(name) > 80 {
		name = strings.TrimSpace(name[:80])
	}
	if name == "" {
		name = "readroom"
	}
	return name + ext
}

func attachment(w http.ResponseWriter, ctype, name string) {
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Disposition",
		fmt.Sprintf(`attachment; filename="export%s"; filename*=UTF-8''%s`, filepath.Ext(name), url.PathEscape(name)))
}

func (s *Server) writeExport(w http.ResponseWriter, r *http.Request, title string, entries []*store.Entry) {
	switch format := r.URL.Query().Get("format"); format {
	case "epub", "":
		var buf bytes.Buffer
		if err := export.EPUB(r.Context(), &buf, title, entries, s.Store.Asset); err != nil {
			s.fail(w, err)
			return
		}
		attachment(w, "application/epub+zip", fileName(title, ".epub"))
		w.Write(buf.Bytes())
	case "md", "markdown":
		md, err := export.MarkdownAll(title, entries, baseURL(r))
		if err != nil {
			s.fail(w, err)
			return
		}
		attachment(w, "text/markdown; charset=utf-8", fileName(title, ".md"))
		io.WriteString(w, md)
	default:
		writeError(w, http.StatusBadRequest, "format must be epub or md")
	}
}

func (s *Server) apiExportEntry(w http.ResponseWriter, r *http.Request) {
	e, err := s.Store.Entry(r.Context(), pathID(r, "id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	// version=translation exports the article as translated: its title, summary
	// and text, with everything else — images, source, dates — as in the original.
	switch version := r.URL.Query().Get("version"); version {
	case "", "original":
	case "translation":
		t, err := s.Store.Translation(r.Context(), e.ID)
		if err != nil {
			s.fail(w, err)
			return
		}
		e.CleanHTML, e.Language = &t.Content, t.Language
		if t.Title != "" {
			e.Title = t.Title
		}
		if t.Summary != "" {
			e.Summary = t.Summary
		}
	default:
		writeError(w, http.StatusBadRequest, "version must be original or translation")
		return
	}
	s.writeExport(w, r, e.Title, []*store.Entry{e})
}

// --- readlists --------------------------------------------------------------

func (s *Server) apiReadlists(w http.ResponseWriter, r *http.Request) {
	lists, err := s.Store.Readlists(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, lists)
}

func (s *Server) apiReadlist(w http.ResponseWriter, r *http.Request) {
	l, err := s.Store.Readlist(r.Context(), pathID(r, "id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, l)
}

func (s *Server) apiCreateReadlist(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	l, err := s.Store.CreateReadlist(r.Context(), in.Name)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, l)
}

func (s *Server) apiRenameReadlist(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	if err := s.Store.RenameReadlist(r.Context(), pathID(r, "id"), in.Name); err != nil {
		s.fail(w, err)
		return
	}
	s.apiReadlist(w, r)
}

func (s *Server) apiDeleteReadlist(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.DeleteReadlist(r.Context(), pathID(r, "id")); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) apiReadlistAdd(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, err := s.Store.Readlist(ctx, pathID(r, "id")); err != nil {
		s.fail(w, err)
		return
	}
	if _, err := s.Store.Entry(ctx, pathID(r, "entry")); err != nil {
		s.fail(w, err)
		return
	}
	if err := s.Store.AddToReadlist(ctx, pathID(r, "id"), pathID(r, "entry")); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) apiReadlistRemove(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.RemoveFromReadlist(r.Context(), pathID(r, "id"), pathID(r, "entry")); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) apiExportReadlist(w http.ResponseWriter, r *http.Request) {
	l, err := s.Store.Readlist(r.Context(), pathID(r, "id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	entries, err := s.Store.ReadlistEntries(r.Context(), l.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.writeExport(w, r, l.Name, entries)
}

// --- whole-collection export / import ---------------------------------------

func (s *Server) apiExportDB(w http.ResponseWriter, r *http.Request) {
	dir, err := os.MkdirTemp("", "readroom-export")
	if err != nil {
		s.fail(w, err)
		return
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "snapshot.db")
	if err := s.Store.Snapshot(r.Context(), path); err != nil {
		s.fail(w, err)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		s.fail(w, err)
		return
	}
	defer f.Close()
	name := "readroom-" + time.Now().Format("2006-01-02") + ".db"
	attachment(w, "application/vnd.sqlite3", name)
	http.ServeContent(w, r, "", time.Now(), f)
}

// apiReset empties the database. It is the one request that destroys everything,
// so it has to say so: {"confirm": "reset"}.
func (s *Server) apiReset(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Confirm string `json:"confirm"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&in); err != nil || in.Confirm != "reset" {
		writeError(w, http.StatusBadRequest, `this deletes everything; send {"confirm": "reset"} to go ahead`)
		return
	}
	// Not under the request's context: once begun it should finish even if the page is closed.
	if err := s.Fetcher.Paused(func() error { return s.Store.Reset(context.Background()) }); err != nil {
		s.fail(w, err)
		return
	}
	s.Log.Warn("database reset: every feed and article deleted")
	w.WriteHeader(http.StatusNoContent)
}

type opml struct {
	XMLName xml.Name      `xml:"opml"`
	Version string        `xml:"version,attr"`
	NS      string        `xml:"xmlns:readroom,attr,omitempty"` // written only; see opmlNS
	Title   string        `xml:"head>title"`
	Body    []opmlOutline `xml:"body>outline"`
}

type opmlOutline struct {
	Text    string `xml:"text,attr"`
	Title   string `xml:"title,attr,omitempty"`
	Type    string `xml:"type,attr,omitempty"`
	XMLURL  string `xml:"xmlUrl,attr,omitempty"`
	HTMLURL string `xml:"htmlUrl,attr,omitempty"`
	// Every other attribute; a feed's settings travel here, see feedFlags.
	Extra    []xml.Attr    `xml:",any,attr"`
	Outlines []opmlOutline `xml:"outline"`
}

// opmlNS is the namespace of the attributes that carry a feed's settings in an
// OPML file, as OPML asks of anything it does not define: readroom:aiSummary,
// readroom:aiCleanup, readroom:preserve, readroom:preserveSince and
// readroom:keepDays. Other readers ignore them.
const opmlNS = "https://github.com/defkode/readroom"

// feedFlags writes a feed's settings as those attributes.
func feedFlags(f *store.Feed) []xml.Attr {
	flag := func(name, value string) xml.Attr {
		return xml.Attr{Name: xml.Name{Local: "readroom:" + name}, Value: value}
	}
	flags := []xml.Attr{
		flag("aiSummary", strconv.FormatBool(f.AISummary)),
		flag("aiCleanup", strconv.FormatBool(f.AICleanup)),
		flag("preserve", strconv.FormatBool(f.Preserve)),
	}
	if f.PreserveSince != nil {
		flags = append(flags, flag("preserveSince", *f.PreserveSince))
	}
	return append(flags, flag("keepDays", strconv.Itoa(f.KeepDays)))
}

// applyFlags sets on a feed the settings an outline carries. One that is absent
// or makes no sense leaves the feed as it was: an import takes what it can.
func applyFlags(f *store.Feed, attrs []xml.Attr) {
	for _, a := range attrs {
		// The prefix stands for the namespace when the file declares it, and for itself when not.
		if a.Name.Space != opmlNS && a.Name.Space != "readroom" {
			continue
		}
		switch a.Name.Local {
		case "aiSummary", "aiCleanup", "preserve":
			on, err := strconv.ParseBool(a.Value)
			if err != nil {
				continue
			}
			switch a.Name.Local {
			case "aiSummary":
				f.AISummary = on
			case "aiCleanup":
				f.AICleanup = on
			case "preserve":
				f.Preserve = on
			}
		case "preserveSince":
			if since, err := parseSince(a.Value); err == nil {
				f.PreserveSince = since
			}
		case "keepDays":
			if days, err := strconv.Atoi(a.Value); err == nil && validKeepDays(days) {
				f.KeepDays = days
			}
		}
	}
}

func (s *Server) apiExportOPML(w http.ResponseWriter, r *http.Request) {
	feeds, err := s.Store.Feeds(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	doc := opml{Version: "2.0", NS: opmlNS, Title: "readroom"}
	groups := map[string]int{}
	for _, f := range feeds {
		if f.Saved {
			continue // not a subscription
		}
		o := opmlOutline{Text: f.Title, Title: f.Title, Type: "rss", XMLURL: f.URL, HTMLURL: f.SiteURL, Extra: feedFlags(f)}
		if f.Category == "" {
			doc.Body = append(doc.Body, o)
			continue
		}
		i, ok := groups[f.Category]
		if !ok {
			doc.Body = append(doc.Body, opmlOutline{Text: f.Category, Title: f.Category})
			i = len(doc.Body) - 1
			groups[f.Category] = i
		}
		doc.Body[i].Outlines = append(doc.Body[i].Outlines, o)
	}
	attachment(w, "text/x-opml; charset=utf-8", "readroom.opml")
	io.WriteString(w, xml.Header)
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	enc.Encode(doc)
}

// apiImportOPML accepts an OPML document as the raw body or a multipart "file" field.
func (s *Server) apiImportOPML(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	var src io.Reader = r.Body
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		file, _, err := r.FormFile("file")
		if err != nil {
			writeError(w, http.StatusBadRequest, "missing file field")
			return
		}
		defer file.Close()
		src = file
	}
	var doc opml
	dec := xml.NewDecoder(src)
	dec.Strict = false
	if err := dec.Decode(&doc); err != nil {
		writeError(w, http.StatusBadRequest, "invalid OPML: "+err.Error())
		return
	}
	added, skipped := 0, 0
	var walk func(outlines []opmlOutline, category string)
	walk = func(outlines []opmlOutline, category string) {
		for _, o := range outlines {
			if feedURL, ok := validFeedURL(o.XMLURL); ok {
				// The name the file gives is kept as the owner's name for the feed, so a rename
				// survives the move; the first fetch drops it where it is only the feed's own title.
				name := o.Title
				if name == "" {
					name = o.Text
				}
				if name == o.XMLURL {
					name = ""
				}
				feed := &store.Feed{URL: feedURL, CustomTitle: name, Category: category, AISummary: true, KeepDays: store.DefaultKeepDays, InitialUnread: store.UnreadRecent}
				applyFlags(feed, o.Extra)
				_, created, err := s.Store.CreateFeed(r.Context(), feed)
				if err == nil && created {
					added++
				} else {
					skipped++
				}
				continue
			}
			name := o.Text
			if name == "" {
				name = o.Title
			}
			walk(o.Outlines, name)
		}
	}
	walk(doc.Body, "")
	if added > 0 {
		s.Fetcher.Kick()
	}
	writeJSON(w, http.StatusOK, map[string]int{"added": added, "skipped": skipped})
}

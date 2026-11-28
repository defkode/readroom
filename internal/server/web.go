package server

import (
	"bytes"
	"context"
	"fmt"
	"html/template"
	"image"
	"image/color"
	"image/png"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"readroom/internal/store"
)

func (s *Server) loadTemplates() {
	funcs := template.FuncMap{
		"ago":  ago,
		"date": longDate,
		"day":  func(v *string) string { return dayOf(v) },
		"deref": func(v *string) string {
			if v == nil {
				return ""
			}
			return *v
		},
		"readWhen": readWhen,
		"shortDay": shortDay,
		"brief":    briefError,
		"static":   func(name string) string { return "/static/" + name + "?v=" + assetVersion },
		"html":     func(v string) template.HTML { return template.HTML(v) }, // content is sanitised on ingest
		"icon": func(name string) template.HTML {
			return template.HTML(`<svg class="icon" aria-hidden="true"><use href="#i-` + name + `"/></svg>`)
		},
	}
	s.pages = map[string]*template.Template{}
	for _, page := range []string{"home", "entries", "browse", "entry", "feeds", "readlists", "login"} {
		s.pages[page] = template.Must(template.New("layout.html").Funcs(funcs).
			ParseFS(templateFS, "templates/layout.html", "templates/"+page+".html"))
	}
}

// ago renders a compact relative time such as "5m", "3h" or "12 Mar".
func ago(v string) string {
	t, err := time.Parse(store.TimeFormat, v)
	if err != nil {
		return ""
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	case t.Year() == time.Now().Year():
		return t.Local().Format("2 Jan")
	}
	return t.Local().Format("2 Jan 2006")
}

func longDate(v string) string {
	t, err := time.Parse(store.TimeFormat, v)
	if err != nil {
		return v
	}
	return t.Local().Format("Monday, 2 January 2006 · 15:04")
}

// readWhen says how long ago an article was read, e.g. "Read 3 days ago"; the
// exact time is in the label's tooltip. Articles read before read times were
// recorded have none.
func readWhen(v *string) string {
	if v == nil {
		return "Read"
	}
	t, err := time.Parse(store.TimeFormat, *v)
	if err != nil {
		return "Read"
	}
	ago := func(n int, unit string) string {
		if n == 1 {
			if unit == "hour" {
				return "Read an hour ago"
			}
			return "Read a " + unit + " ago"
		}
		return fmt.Sprintf("Read %d %ss ago", n, unit)
	}
	const day = 24 * time.Hour
	switch d := time.Since(t); {
	case d < time.Minute:
		return "Read just now"
	case d < time.Hour:
		return ago(int(d.Minutes()), "minute")
	case d < day:
		return ago(int(d.Hours()), "hour")
	case d < 2*day:
		return "Read yesterday"
	case d < 14*day:
		return ago(int(d/day), "day")
	case d < 60*day:
		return ago(int(d/(7*day)), "week")
	case d < 365*day:
		return ago(int(d/(30*day)), "month")
	default:
		return ago(int(d/(365*day)), "year")
	}
}

// shortDay renders a stored time as a day, e.g. "3 Nov" (with the year if it is not this one).
func shortDay(v *string) string {
	if v == nil {
		return ""
	}
	t, err := time.Parse(store.TimeFormat, *v)
	if err != nil {
		return ""
	}
	t = t.Local()
	if t.Year() != time.Now().Year() {
		return t.Format("2 Jan 2006")
	}
	return t.Format("2 Jan")
}

// briefError turns a fetch error into a few words fit for a list.
func briefError(msg string) string {
	switch low := strings.ToLower(msg); {
	case strings.HasPrefix(msg, "HTTP "):
		return msg
	case strings.HasPrefix(low, "not a feed"):
		return "no longer a feed"
	case strings.Contains(low, "no such host"):
		return "address not found"
	case strings.Contains(low, "timeout") || strings.Contains(low, "deadline exceeded"):
		return "timed out"
	case strings.Contains(low, "connection refused"):
		return "connection refused"
	case strings.Contains(low, "certificate"):
		return "certificate problem"
	}
	if r := []rune(msg); len(r) > 60 {
		return string(r[:60]) + "…"
	}
	return msg
}

func dayOf(v *string) string {
	if v == nil || len(*v) < 10 {
		return ""
	}
	return (*v)[:10]
}

type navGroup struct {
	Category string
	Unread   int
	Feeds    []*store.Feed
}

// shell is the data every page needs to draw the sidebar and tab bar.
type shell struct {
	Title     string
	Tab       string // which tab-bar item is active
	Active    string // which sidebar row is active, e.g. "view:unread", "feed:3"
	Back      string // when set, the top bar shows a back button to this URL
	Auth      bool
	Reader    bool // article view: no title in the top bar, no tab bar
	Unread    int
	Groups    []navGroup
	Broken    []*store.Feed // feeds that have stopped updating, for the notice and the Manage page
	Saved     *store.Feed   // the home of articles saved by address; not one of the Groups
	Readlists []*store.Readlist
	Page      any
}

func (s *Server) shell(r *http.Request, title, tab, active string) (*shell, error) {
	feeds, err := s.Store.Feeds(r.Context())
	if err != nil {
		return nil, err
	}
	lists, err := s.Store.Readlists(r.Context())
	if err != nil {
		return nil, err
	}
	sh := &shell{Title: title, Tab: tab, Active: active, Auth: s.Token != "", Readlists: lists}
	for _, f := range feeds {
		sh.Unread += f.Unread
		if f.Saved {
			sh.Saved = f
			continue
		}
		if f.Broken {
			sh.Broken = append(sh.Broken, f)
		}
		if n := len(sh.Groups); n == 0 || sh.Groups[n-1].Category != f.Category {
			sh.Groups = append(sh.Groups, navGroup{Category: f.Category})
		}
		g := &sh.Groups[len(sh.Groups)-1]
		g.Feeds = append(g.Feeds, f)
		g.Unread += f.Unread
	}
	return sh, nil
}

// pageCSP makes the browser enforce that the app is self-contained: scripts,
// styles and fonts may only come from this server, so it works with no internet.
// Images and media are the one exception, because articles that were not
// preserved still point at their original sites.
const pageCSP = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; font-src 'self'; " +
	"img-src 'self' data: https: http:; media-src 'self' https: http:; frame-src https:; " +
	"object-src 'none'; base-uri 'none'; form-action 'self'"

func (s *Server) render(w http.ResponseWriter, page, block string, data any) {
	var buf bytes.Buffer
	if err := s.pages[page].ExecuteTemplate(&buf, block, data); err != nil {
		s.Log.Error("render", "page", page, "err", err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", pageCSP)
	w.Write(buf.Bytes())
}

func (s *Server) webFail(w http.ResponseWriter, err error) {
	if err == store.ErrNotFound {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}
	s.Log.Error("page failed", "err", err)
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

// --- pages ------------------------------------------------------------------

type entriesPage struct {
	Entries    []*store.Entry
	More       string // URL of the next page of items, empty at the end
	View       string
	Tabs       []viewTab         // unread / all / starred switcher, keeping the current scope
	Hidden     map[string]string // scope fields the search form must carry along
	Query      string
	Period     string            // today, week or month when the list is narrowed by publication date
	Periods    []struct{ Name, Label string }
	FeedID     int64
	Category   *string
	ListID     int64           // set in a readlist, where each row offers removal
	CanMark    bool            // bulk "mark as read" applies here: a feed, a category or everything
	Unread     int64           // how many articles "mark all as read" would mark
	Feed       *store.Feed     // set when the list is one feed, whose settings can be opened here
	List       *store.Readlist // set when the list is one readlist, which can be renamed, exported and deleted here
	Notice     bool            // the list of everything unread says, like Home, that feeds have stopped updating
	Reading    []*store.Entry  // articles begun and not finished, offered there too
	HiddenView bool            // the list of hidden articles, whose rows offer to show them again
	ByArrival  bool            // the list is in arrival order, which "this and older" must follow
	Saved      bool            // the list of saved articles, which is where another is saved
	SaveURL    string          // an address handed over to be saved at once (shared from another app)
	Categories []string        // for the feed settings sheet
	Lists      listsSheet      // for the readlists sheet
	Empty      string
}

// listing is what a list page was asked for: which entries, in which view, and
// how the page around them is titled and marked.
type listing struct {
	filter store.EntryFilter
	view   string          // unread, all, starred or hidden
	scope  url.Values      // what narrows the list (a feed, a category or a readlist), as query parameters
	period string          // today, week or month: narrowed to what was published since then
	feed   *store.Feed     // set when the scope is one feed
	list   *store.Readlist // set when the scope is one readlist
	empty  string          // what to say when nothing matches

	title, tab, active string // for the shell: page title, tab-bar item, sidebar row
}

// scoped reports whether the list is narrowed to a feed, category or readlist.
func (l *listing) scoped() bool { return len(l.scope) > 0 }

// filtered reports whether a search or a period picks articles out of the list.
func (l *listing) filtered() bool { return l.filter.Query != "" || l.period != "" }

// picked is the search and the period as query parameters, for links that keep them.
func (l *listing) picked() url.Values {
	v := url.Values{}
	if l.filter.Query != "" {
		v.Set("q", l.filter.Query)
	}
	if l.period != "" {
		v.Set("period", l.period)
	}
	return v
}

// link builds an address within the same scope.
func (l *listing) link(extra url.Values) string {
	v := url.Values{}
	for k, vals := range l.scope {
		v[k] = vals
	}
	for k, vals := range extra {
		v[k] = vals
	}
	return "/?" + v.Encode()
}

// listingFor works out the list a request asks for: first its scope, then its view.
func (s *Server) listingFor(ctx context.Context, q url.Values) (*listing, error) {
	l := &listing{filter: entryFilter(q), view: q.Get("view"), scope: url.Values{},
		title: "Unread", tab: "home", active: "view:unread", empty: "Nothing here yet."}
	f := &l.filter
	f.Limit = 40
	if f.Since != "" {
		l.period = q.Get("period")
	}

	switch {
	case f.ReadlistID != 0:
		list, err := s.Store.Readlist(ctx, f.ReadlistID)
		if err != nil {
			return nil, err
		}
		id := strconv.FormatInt(list.ID, 10)
		l.list, l.title, l.tab, l.active = list, list.Name, "lists", "list:"+id
		l.scope.Set("readlist_id", id)
		if l.view == "" {
			l.view = "all"
		}
	case f.FeedID != 0:
		feed, err := s.Store.Feed(ctx, f.FeedID)
		if err != nil {
			return nil, err
		}
		id := strconv.FormatInt(feed.ID, 10)
		l.feed, l.title, l.tab, l.active = feed, feed.Title, "browse", "feed:"+id
		if feed.Saved && l.view == "" {
			// A collection the owner made, like a readlist: what was read is still wanted here.
			l.view = "all"
		}
		l.scope.Set("feed_id", id)
	case f.Category != nil:
		l.title, l.tab, l.active = *f.Category, "browse", "cat:"+*f.Category
		if l.title == "" {
			l.title = "Uncategorised"
		}
		l.scope.Set("category", *f.Category)
	}

	switch l.view {
	case "", "unread":
		l.view = "unread"
		unread := false
		f.Read = &unread
		// What arrived last comes first, so a newly added feed's articles are not
		// buried among older ones; the other views are an archive, by publication.
		f.ByArrival = true
		l.empty = "You're all caught up."
	case "starred":
		starred := true
		f.Starred = &starred
		l.empty = "No starred articles."
		if !l.scoped() {
			l.title, l.tab, l.active = "Starred", "starred", "view:starred"
		}
	case "hidden":
		// What the owner put away, across everything; the one place it can be brought back.
		*f = store.EntryFilter{Hidden: true, Query: f.Query, Since: f.Since, Before: f.Before, Limit: f.Limit}
		l.scope, l.feed, l.list = url.Values{}, nil, nil
		l.empty = "Nothing is hidden."
		l.title, l.tab, l.active = "Hidden articles", "manage", "hidden"
	default:
		l.view = "all"
		if l.feed != nil && l.feed.Saved {
			// In the order they were saved, the latest first; when each was published says little here.
			f.ByArrival = true
			l.empty = "Nothing saved yet. Paste an article's address above, or share a page to Readroom from your phone's browser."
		}
		if !l.scoped() {
			l.title, l.tab, l.active = "All articles", "home", "view:all"
		}
	}
	switch {
	case f.Query != "":
		l.empty = "No matches."
	case l.period != "":
		l.empty = "Nothing published in that time."
	}
	return l, nil
}

// viewTabs is the Unread / All / Starred switcher for a list, each tab saying
// how many articles it holds in the list's scope, search and period, which its link keeps.
func (s *Server) viewTabs(ctx context.Context, l *listing) ([]viewTab, error) {
	if l.view == "hidden" {
		return nil, nil // not a view of a list: it has no siblings
	}
	var tabs []viewTab
	for _, t := range [][2]string{{"unread", "Unread"}, {"all", "All"}, {"starred", "Starred"}} {
		count := store.EntryFilter{FeedID: l.filter.FeedID, Category: l.filter.Category,
			ReadlistID: l.filter.ReadlistID, Query: l.filter.Query, Since: l.filter.Since}
		switch t[0] {
		case "unread":
			unread := false
			count.Read = &unread
		case "starred":
			starred := true
			count.Starred = &starred
		}
		n, err := s.Store.CountEntries(ctx, count)
		if err != nil {
			return nil, err
		}
		to := l.picked()
		to.Set("view", t[0])
		tabs = append(tabs, viewTab{Label: t[1], URL: l.link(to), Active: l.view == t[0], Count: n})
	}
	return tabs, nil
}

// homePage is where the reader opens: the categories to read by, not one list of
// everything. Lists of everything still answer at /?view=unread and /?view=all.
type homePage struct {
	Notice  bool           // the place to say that feeds have stopped updating
	Reading []*store.Entry // articles begun and not finished
}

func (s *Server) pageHome(w http.ResponseWriter, r *http.Request) {
	sh, err := s.shell(r, "Home", "home", "home")
	if err != nil {
		s.webFail(w, err)
		return
	}
	reading, err := s.Store.InProgress(r.Context(), 3)
	if err != nil {
		s.webFail(w, err)
		return
	}
	sh.Page = homePage{Notice: true, Reading: reading}
	s.render(w, "home", "layout.html", sh)
}

func (s *Server) pageEntries(w http.ResponseWriter, r *http.Request) {
	ctx, q := r.Context(), r.URL.Query()
	if len(q) == 0 {
		s.pageHome(w, r)
		return
	}
	l, err := s.listingFor(ctx, q)
	if err != nil {
		s.webFail(w, err)
		return
	}
	f := l.filter
	entries, err := s.Store.Entries(ctx, f)
	if err != nil {
		s.webFail(w, err)
		return
	}
	page := entriesPage{Entries: entries, View: l.view, Query: f.Query, Period: l.period, Periods: periods, Hidden: map[string]string{"view": l.view},
		FeedID: f.FeedID, Category: f.Category, ListID: f.ReadlistID, Empty: l.empty, Feed: l.feed, List: l.list,
		Notice: !l.scoped() && l.view == "unread" && f.Query == "", HiddenView: l.view == "hidden", ByArrival: f.ByArrival,
		// Bulk marking covers a whole feed, category or everything, so it is not offered
		// where the list shows a narrower selection (a readlist, starred, hidden, a search, a period).
		CanMark: f.ReadlistID == 0 && l.view != "starred" && l.view != "hidden" && !l.filtered()}
	for k := range l.scope {
		page.Hidden[k] = l.scope.Get(k)
	}
	if l.feed != nil && l.feed.Saved {
		// Not a subscription: no feed settings, but the place to save another article.
		page.Feed, page.Saved, page.SaveURL = nil, true, q.Get("save")
	}
	if next := cursor(entries, f); next != "" {
		more := l.picked()
		more.Set("view", l.view)
		more.Set("before", next)
		more.Set("partial", "1")
		page.More = l.link(more)
	}
	if q.Get("partial") != "" {
		// A further page of rows for "Load more": none of the chrome below is needed.
		s.render(w, "entries", "items", page)
		return
	}

	if page.Notice {
		// Opening an article takes it out of Unread, so one left half-read needs a way back.
		if page.Reading, err = s.Store.InProgress(ctx, 3); err != nil {
			s.webFail(w, err)
			return
		}
	}
	if page.Tabs, err = s.viewTabs(ctx, l); err != nil {
		s.webFail(w, err)
		return
	}
	if page.CanMark {
		if page.Unread, err = s.Store.CountUnread(ctx, store.ReadScope{FeedID: f.FeedID, Category: f.Category}); err != nil {
			s.webFail(w, err)
			return
		}
	}
	if page.Feed != nil {
		if page.Categories, err = s.Store.Categories(ctx); err != nil {
			s.webFail(w, err)
			return
		}
	}
	sh, err := s.shell(r, l.title, l.tab, l.active)
	if err != nil {
		s.webFail(w, err)
		return
	}
	for _, list := range sh.Readlists {
		page.Lists.Lists = append(page.Lists.Lists, listMembership{Readlist: list})
	}
	switch {
	case f.ReadlistID != 0:
		sh.Back = "/readlists"
	case l.scoped():
		sh.Back = "/browse"
	case l.view == "unread" || l.view == "all":
		sh.Back = "/" // everything at once is reached from Home, by its search
	}
	sh.Page = page
	s.render(w, "entries", "layout.html", sh)
}

func (s *Server) pageBrowse(w http.ResponseWriter, r *http.Request) {
	sh, err := s.shell(r, "Feeds", "browse", "")
	if err != nil {
		s.webFail(w, err)
		return
	}
	s.render(w, "browse", "layout.html", sh)
}

var sharedLink = regexp.MustCompile(`https?://[^\s<>"]+`)

// pageSave is where another app's "Share" lands (see the manifest): it finds the
// address in what was shared and hands it to the saved articles' page, whose
// form saves it through the API like one typed in.
func (s *Server) pageSave(w http.ResponseWriter, r *http.Request) {
	feed, err := s.Store.SavedFeed(r.Context())
	if err != nil {
		s.webFail(w, err)
		return
	}
	q := r.URL.Query()
	to := url.Values{"feed_id": {strconv.FormatInt(feed.ID, 10)}}
	// Browsers share a page as its address, or as text that ends with it.
	for _, field := range []string{"url", "text", "title"} {
		if link := sharedLink.FindString(q.Get(field)); link != "" {
			to.Set("save", link)
			break
		}
	}
	http.Redirect(w, r, "/?"+to.Encode(), http.StatusSeeOther)
}

type viewTab struct {
	Label, URL string
	Active     bool
	Count      int64 // articles this view holds in the current scope, search and period
}

type entryPage struct {
	Entry     *store.Entry
	Lists     listsSheet
	FirstRead bool // this very visit marked it read, so there is no earlier reading to report
	Teaser    bool // the feed sends only teasers and this article has no fuller copy: offer one
	Paragraph []string
	// AudioUntil is the day the recording will be deleted, e.g. "14 Dec".
	AudioUntil string
	// On paper only: a QR code of the original's address, and a short name for the file a print is saved as.
	QR        template.HTML
	PrintName string

	// What is shown: the article's own title and text, or their translation.
	Title string
	Body  string
	// Language is the owner's language by name ("Polish"); empty when none is set,
	// and then nothing offers a translation.
	Language    string
	Translation translationView
	// Lang is the language of the text on the page ("en"), when it is known.
	Lang string
	// Unedited says the page shows the article as it came although it has a clean copy.
	Unedited bool
	// SameLanguage says the article is already in the owner's language, so there is nothing to translate.
	SameLanguage bool
}

// translationView is what the article page says about the article's translation.
type translationView struct {
	Language string // the language it is in, or is being made in, by name
	Code     string // the same as a code, for the lang attribute: "pl"
	Model    string
	Shown    bool // the page shows the translation rather than the original
}

// listsSheet is the readlists sheet's data: every list, and for an article which hold it.
type listsSheet struct {
	EntryID int64 // 0 in a list of articles, where the script supplies the row's article
	Lists   []listMembership
}

type listMembership struct {
	*store.Readlist
	Member bool
}

func (s *Server) pageEntry(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := pathID(r, "id")
	e, err := s.Store.Entry(ctx, id)
	if err != nil {
		s.webFail(w, err)
		return
	}
	firstRead := !e.Read
	if firstRead {
		read := true
		s.Store.UpdateEntry(ctx, id, store.EntryPatch{Read: &read})
		now := store.Now()
		e.Read, e.ReadAt = true, &now
	}
	sh, err := s.shell(r, e.Title, "", "")
	if err != nil {
		s.webFail(w, err)
		return
	}
	sh.Back, sh.Reader = "/", true
	if ref, err := url.Parse(r.Referer()); err == nil && ref.Host == r.Host && ref.Path == "/" {
		sh.Back = ref.RequestURI()
	}
	member := map[int64]bool{}
	for _, lid := range e.Readlists {
		member[lid] = true
	}
	page := entryPage{Entry: e, Paragraph: paragraphs(e.Summary), FirstRead: firstRead, Lists: listsSheet{EntryID: e.ID}}
	page.PrintName = printName(e)
	page.Title, page.Body, page.Lang = e.Title, e.Body(), e.Language
	page.SameLanguage = e.Language != "" && e.Language == s.Language
	// The article as it came, for whoever doubts the clean copy. A translation is of
	// the clean copy, so it is not shown over the unedited text.
	page.Unedited = e.Cleaned && r.URL.Query().Get("unedited") != ""
	if page.Unedited {
		page.Body = e.Source()
	}
	if s.Language != "" {
		page.Language = languageName(s.Language)
	}
	if e.Translation != "" {
		page.Translation = translationView{Language: languageName(e.TranslationLanguage), Code: e.TranslationLanguage, Model: e.TranslationModel}
	}
	// A translation that has arrived is what the article opens in; the original is one tap away.
	if e.Translation == store.TranslationReady && r.URL.Query().Get("original") == "" && !page.Unedited {
		if t, err := s.Store.Translation(ctx, id); err == nil {
			page.Translation.Shown = true
			page.Body, page.Lang = t.Content, t.Language
			if t.Title != "" {
				page.Title = t.Title
			}
			if t.Summary != "" {
				page.Paragraph = paragraphs(t.Summary)
			}
		}
	}
	if e.URL != "" {
		page.QR = qrSVG(e.URL)
	}
	if made, err := time.Parse(store.TimeFormat, e.AudioAt); err == nil {
		until := made.AddDate(0, 0, store.AudioKeepDays).Format(store.TimeFormat)
		page.AudioUntil = shortDay(&until)
	}
	for _, g := range sh.Groups {
		for _, feed := range g.Feeds {
			if feed.ID == e.FeedID {
				page.Teaser = feed.TeaserOnly && !feed.Preserve && !e.Preserved && e.URL != ""
			}
		}
	}
	for _, l := range sh.Readlists {
		page.Lists.Lists = append(page.Lists.Lists, listMembership{Readlist: l, Member: member[l.ID]})
	}
	sh.Page = page
	s.render(w, "entry", "layout.html", sh)
}

// printName is what a printed article is called: browsers name the PDF after the
// page's title, and a whole headline with the app's name makes an unwieldy file.
// It is the source and the headline's first sentence or so, e.g.
// "onet.pl - Polski profesor pracuje z twórcami AI w USA".
func printName(e *store.Entry) string {
	const longest = 60
	title := strings.Join(strings.Fields(e.Title), " ")
	if cut := strings.IndexAny(title, ".?!:"); cut >= 20 {
		title = title[:cut]
	}
	if r := []rune(title); len(r) > longest {
		title = string(r[:longest])
		if cut := strings.LastIndex(title, " "); cut > longest/2 {
			title = title[:cut]
		}
	}
	title = strings.Trim(title, " ,;-–—")
	if title == "" {
		return e.FeedTitle
	}
	return e.FeedTitle + " - " + title
}

var blankLines = regexp.MustCompile(`\n\s*\n|\n`)

func paragraphs(text string) []string {
	var out []string
	for _, p := range blankLines.Split(text, -1) {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (s *Server) pageFeeds(w http.ResponseWriter, r *http.Request) {
	sh, err := s.shell(r, "Manage feeds", "manage", "manage")
	if err != nil {
		s.webFail(w, err)
		return
	}
	cats, err := s.Store.Categories(r.Context())
	if err != nil {
		s.webFail(w, err)
		return
	}
	sh.Page = cats
	s.render(w, "feeds", "layout.html", sh)
}

func (s *Server) pageReadlists(w http.ResponseWriter, r *http.Request) {
	sh, err := s.shell(r, "Readlists", "lists", "lists")
	if err != nil {
		s.webFail(w, err)
		return
	}
	s.render(w, "readlists", "layout.html", sh)
}

// asset serves a preserved image straight from the database.
func (s *Server) asset(w http.ResponseWriter, r *http.Request) {
	a, err := s.Store.Asset(r.Context(), r.PathValue("sha"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", a.MIME)
	h.Set("Cache-Control", "private, max-age=31536000, immutable")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox") // inert if opened directly
	w.Write(a.Data)
}

// --- login ------------------------------------------------------------------

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	if s.authorized(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.render(w, "login", "layout.html", &shell{Title: "Sign in", Tab: "login", Page: r.URL.Query().Get("error") != ""})
}

func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	token := r.FormValue("token")
	r.Header.Set("Authorization", "Bearer "+token)
	if s.Token == "" || !s.authorized(r) {
		http.Redirect(w, r, "/login?error=1", http.StatusSeeOther)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: token, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: baseURL(r)[:5] == "https", MaxAge: 400 * 24 * 3600})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// --- installable web app ----------------------------------------------------

func (s *Server) manifest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/manifest+json")
	w.Write([]byte(`{
  "name": "Readroom",
  "short_name": "Readroom",
  "description": "Self-hosted feed reader",
  "start_url": "/",
  "scope": "/",
  "display": "standalone",
  "background_color": "#f1f1f3",
  "theme_color": "#f1f1f3",
  "share_target": {"action": "/save", "method": "GET", "params": {"title": "title", "text": "text", "url": "url"}},
  "icons": [
    {"src": "/icon/192.png", "sizes": "192x192", "type": "image/png", "purpose": "any maskable"},
    {"src": "/icon/512.png", "sizes": "512x512", "type": "image/png", "purpose": "any maskable"}
  ]
}`))
}

var iconCache sync.Map // size -> []byte

// icon draws the app icon (a feed glyph on the accent colour) at the requested size.
func (s *Server) icon(w http.ResponseWriter, r *http.Request) {
	size, _ := strconv.Atoi(strings.TrimSuffix(r.PathValue("file"), ".png"))
	if size != 180 && size != 192 && size != 512 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(iconPNG(size))
}

func iconPNG(size int) []byte {
	if b, ok := iconCache.Load(size); ok {
		return b.([]byte)
	}
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	bg := [3]float64{0xe8, 0x59, 0x0c}
	n := float64(size)
	// Glyph geometry in unit coordinates, origin at the glyph's bottom-left corner.
	ox, oy, span := 0.29, 0.71, 0.42
	cover := func(dist, half float64) float64 { // anti-aliased coverage of a stroke/disc edge
		return math.Max(0, math.Min(1, (half-dist)*n+0.5))
	}
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			px, py := (float64(x)+0.5)/n-ox, oy-(float64(y)+0.5)/n
			d := math.Hypot(px, py)
			a := cover(math.Hypot(px-0.045, py-0.045), 0.06) // the dot
			if px >= -0.01 && py >= -0.01 {
				a = math.Max(a, cover(math.Abs(d-span*0.55), 0.04))
				a = math.Max(a, cover(math.Abs(d-span), 0.04))
			}
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8(bg[0] + (255-bg[0])*a), G: uint8(bg[1] + (255-bg[1])*a), B: uint8(bg[2] + (255-bg[2])*a), A: 255,
			})
		}
	}
	var buf bytes.Buffer
	png.Encode(&buf, img)
	iconCache.Store(size, buf.Bytes())
	return buf.Bytes()
}

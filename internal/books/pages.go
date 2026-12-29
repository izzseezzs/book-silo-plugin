package books

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httproute"

	"github.com/izzseezzs/book-silo-plugin/internal/chaptarr"
)

//go:embed page.html
var pageSource string

var pageHTML = lockDown(pageSource)

// lockDown lets the page run only its own script. Silo drops the header that
// normally does this, so it is written into the page.
func lockDown(page string) []byte {
	_, rest, _ := strings.Cut(page, "<script>")
	script, _, _ := strings.Cut(rest, "</script>")
	sum := sha256.Sum256([]byte(script))
	policy := "default-src 'none'; script-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'; style-src 'unsafe-inline'; " +
		"img-src 'self' https:; connect-src 'self'; base-uri 'none'; form-action 'none'"
	return []byte(strings.Replace(page, "<title>", `<meta http-equiv="Content-Security-Policy" content="`+policy+"\">\n<title>", 1))
}

const (
	pageSize = 50
	// Below the gRPC message limit of 4 MiB.
	maxCover = 3 << 20
)

var (
	findPath = regexp.MustCompile(`^/api/find/([0-9]{1,9})$`)
	// A cover Chaptarr stores, as it names it and as the page asks for it.
	storedCover = regexp.MustCompile(`^/MediaCover/Books/([0-9]{1,9}/[A-Za-z0-9_-]+\.(?:jpg|jpeg|png|gif|webp))$`)
	coverPath   = regexp.MustCompile(`^/api/cover/([0-9]{1,9})/([A-Za-z0-9_-]+\.(?:jpg|jpeg|png|gif|webp))$`)
)

type pages struct {
	pluginv1.UnimplementedHttpRoutesServer
	s *Server
}

func (p *pages) Handle(ctx context.Context, req *pluginv1.HandleHTTPRequest) (*pluginv1.HandleHTTPResponse, error) {
	// Silo only checks that the visitor is signed in, so every route is
	// checked here.
	method, path := req.GetMethod(), req.GetPath()
	page := method == http.MethodGet && path == "/books"
	viewer, known := httproute.ViewerOf(req)
	if res := p.s.gate.refusal(ctx, viewer, known, page, prefersSwedish(httproute.Header(req, "Accept-Language"))); res != nil {
		return res, nil
	}
	res := p.answer(ctx, req, method, path, page, viewer)
	if viewer.Admin {
		return res, nil
	}
	// Chaptarr's own words can name the server's address and folders.
	switch code := int(res.GetStatusCode()); {
	case code >= 500:
		return fail(code, "Chaptarr is not available right now. Try again later."), nil
	case code == http.StatusUnprocessableEntity:
		return fail(code, "Chaptarr could not do that. Ask an admin."), nil
	}
	return res, nil
}

func (p *pages) answer(ctx context.Context, req *pluginv1.HandleHTTPRequest, method, path string, page bool, viewer httproute.Viewer) *pluginv1.HandleHTTPResponse {
	if page {
		return reply(http.StatusOK, "text/html; charset=utf-8", pageHTML)
	}
	admin := viewer.Admin
	get := method == http.MethodGet
	switch {
	case get && path == "/api/ping":
		return ok(map[string]any{})
	case get && path == "/api/job":
		return p.s.jobs.answer(query(req, "id"), viewer.UserID)
	}
	client, found, err := p.s.current()
	if err != nil {
		return fail(http.StatusServiceUnavailable, err.Error())
	}

	// These can take longer than Silo waits for an answer.
	slow := func(work func(ctx context.Context) *pluginv1.HandleHTTPResponse) *pluginv1.HandleHTTPResponse {
		return p.s.jobs.run(viewer.UserID, work)
	}
	switch {
	case get && path == "/api/setup":
		return p.setup(ctx, client, admin)
	case get && path == "/api/search":
		term := query(req, "term")
		if len(term) < 2 || len(term) > 200 {
			return fail(http.StatusBadRequest, "Enter a title or an author.")
		}
		if res := p.tooFast(p.s.searches, viewer); res != nil {
			return res
		}
		return slow(func(ctx context.Context) *pluginv1.HandleHTTPResponse {
			return p.search(ctx, client, found, term, viewer.UserID)
		})
	case get && path == "/api/books":
		return p.books(ctx, client, req, viewer)
	case get && path == "/api/queue":
		return p.queue(ctx, client, admin)
	case get && path == "/api/mine":
		return slow(func(ctx context.Context) *pluginv1.HandleHTTPResponse { return p.mine(ctx, client, viewer) })
	case get && coverPath.MatchString(path):
		return p.cover(ctx, client, path)
	case method != http.MethodPost:
		return fail(http.StatusNotFound, "Not found.")
	case !sentAsJSON(req):
		return fail(http.StatusUnsupportedMediaType, "This call must be sent as JSON.")
	case path == "/api/add":
		return slow(func(ctx context.Context) *pluginv1.HandleHTTPResponse {
			return p.add(ctx, client, found, req.GetBody(), viewer)
		})
	case path == "/api/seen":
		return p.seen(ctx, req.GetBody(), viewer)
	case findPath.MatchString(path):
		if res := p.tooFast(p.s.actions, viewer); res != nil {
			return res
		}
		id, _ := strconv.Atoi(findPath.FindStringSubmatch(path)[1])
		if err := client.SearchBook(ctx, id); err != nil {
			return upstream(err)
		}
		return ok(map[string]any{"started": true})
	case cancelPath.MatchString(path):
		return slow(func(ctx context.Context) *pluginv1.HandleHTTPResponse {
			return p.cancel(ctx, client, cancelPath.FindStringSubmatch(path)[1], viewer)
		})
	}
	return fail(http.StatusNotFound, "Not found.")
}

// prefersSwedish reports whether a browser names Swedish before English.
func prefersSwedish(accept string) bool {
	for _, part := range strings.Split(strings.ToLower(accept), ",") {
		switch tag := strings.TrimSpace(part); {
		case strings.HasPrefix(tag, "sv"):
			return true
		case strings.HasPrefix(tag, "en"):
			return false
		}
	}
	return false
}

func query(req *pluginv1.HandleHTTPRequest, key string) string {
	return strings.TrimSpace(req.GetQuery().GetFields()[key].GetStringValue())
}

func (p *pages) setup(ctx context.Context, client *chaptarr.Client, admin bool) *pluginv1.HandleHTTPResponse {
	folders, err := client.RootFolders(ctx)
	if err != nil {
		return upstream(err)
	}
	profiles, err := client.QualityProfiles(ctx)
	if err != nil {
		return upstream(err)
	}
	names := map[int]string{}
	for _, q := range profiles {
		names[q.ID] = q.Name
	}
	out := map[string]any{"admin": admin}
	for _, format := range []string{audiobook, ebook} {
		t := targetFor(format, folders)
		t.QualityProfile = names[t.qualityProfileID]
		if !admin {
			t = target{Problem: t.problemFor(format, admin)}
		}
		out[format] = t
	}
	return ok(out)
}

// row is a book as the page shows it.
type row struct {
	ID       string            `json:"id"`
	Title    string            `json:"title"`
	Author   string            `json:"author"`
	Series   string            `json:"series,omitempty"`
	Year     int               `json:"year,omitempty"`
	Narrator string            `json:"narrator,omitempty"`
	Overview string            `json:"overview,omitempty"`
	Cover    string            `json:"cover,omitempty"`
	Format   string            `json:"format,omitempty"`
	State    string            `json:"state,omitempty"`
	Formats  map[string]string `json:"formats,omitempty"`
	Percent  int               `json:"percent,omitempty"`
	// By is who added the book, told only to admins and to that person.
	By      string `json:"by,omitempty"`
	Mine    bool   `json:"mine,omitempty"`
	New     bool   `json:"new,omitempty"`
	Request string `json:"request,omitempty"`
	Cancel  bool   `json:"cancel,omitempty"`
}

// setState compares a book with what is being downloaded, by book ID.
func (r *row) setState(b chaptarr.Book, active map[int]int) {
	r.State = "wanted"
	if percent, downloading := active[b.ID]; downloading {
		r.State, r.Percent = "downloading", percent
	} else if b.HasFiles {
		r.State = "downloaded"
	}
}

// active returns the progress of each book in the download queue. The lists
// still work without it.
func (p *pages) active(ctx context.Context, client *chaptarr.Client) map[int]int {
	out := map[int]int{}
	items, _, err := client.Queue(ctx)
	if err != nil {
		return out
	}
	for _, q := range items {
		if q.BookID != 0 {
			out[q.BookID] = percent(q)
		}
	}
	return out
}

func describe(b chaptarr.Book, base string) row {
	r := row{Title: b.Title, Series: b.SeriesTitle, Overview: b.Overview, Format: b.MediaType,
		Narrator: strings.Join(b.NarratorNames, ", "), Cover: coverURL(b, base)}
	if b.Author != nil {
		r.Author = b.Author.Name
	}
	if b.ReleaseDate != nil && b.ReleaseDate.Year() > 1 {
		r.Year = b.ReleaseDate.Year()
	}
	return r
}

// coverURL returns where the page loads a cover: through the plugin when
// Chaptarr has stored it, otherwise from the book site it was found on.
// Chaptarr's own proxy for those needs a login, so it is not used.
func coverURL(b chaptarr.Book, base string) string {
	remote := b.RemoteCover
	for _, img := range b.Images {
		if img.CoverType != "cover" {
			continue
		}
		path, _, _ := strings.Cut(strings.TrimPrefix(img.URL, base), "?")
		if m := storedCover.FindStringSubmatch(path); m != nil {
			// The 500 pixel copy. Chaptarr sends the original when it has none.
			return "api/cover/" + strings.Replace(m[1], "/cover.", "/cover-500.", 1)
		}
		if remote == "" {
			remote = img.RemoteURL
		}
		if remote == "" {
			remote = img.URL
		}
	}
	if rest, found := strings.CutPrefix(remote, "http://"); found {
		remote = "https://" + rest
	}
	if u, err := url.Parse(remote); err != nil || u.Scheme != "https" || u.Host == "" {
		return ""
	}
	return remote
}

func copyState(copies []chaptarr.Copy) string {
	state := ""
	for _, c := range copies {
		if c.HasFiles {
			return "downloaded"
		}
		if c.Monitored {
			state = "wanted"
		}
	}
	return state
}

func (p *pages) search(ctx context.Context, client *chaptarr.Client, found *results, term string, user int) *pluginv1.HandleHTTPResponse {
	raws, err := p.lookup(ctx, client, term)
	if err != nil {
		return upstream(err)
	}
	rows := []row{}
	for _, raw := range raws {
		var b chaptarr.Book
		if json.Unmarshal(raw, &b) != nil || b.ForeignBookID == "" || b.Title == "" {
			continue
		}
		found.put(user, b.ForeignBookID, raw)
		r := describe(b, client.BasePath())
		r.ID, r.Format = b.ForeignBookID, ""
		r.Formats = map[string]string{audiobook: copyState(b.LocalAudiobooks), ebook: copyState(b.LocalEbooks)}
		rows = append(rows, r)
	}
	return ok(map[string]any{"items": rows, "down": len(rows) == 0 && !p.searchWorks(ctx, client)})
}

// lookup searches with a few at a time, whoever asks.
func (p *pages) lookup(ctx context.Context, client *chaptarr.Client, term string) ([]json.RawMessage, error) {
	select {
	case p.s.lookups <- struct{}{}:
		defer func() { <-p.s.lookups }()
	case <-ctx.Done():
		return nil, chaptarr.ErrTimeout
	}
	return client.Lookup(ctx, term)
}

// searchWorks tells a search without results from a book site that is down.
// Chaptarr answers both with an empty list, so this searches for something
// that always exists.
func (p *pages) searchWorks(ctx context.Context, client *chaptarr.Client) bool {
	p.s.mu.RLock()
	until := p.s.searchOK
	p.s.mu.RUnlock()
	if time.Now().Before(until) {
		return true
	}
	raws, err := p.lookup(ctx, client, "harry potter")
	if err != nil || len(raws) == 0 {
		return false
	}
	p.s.mu.Lock()
	p.s.searchOK = time.Now().Add(5 * time.Minute)
	p.s.mu.Unlock()
	return true
}

// The orders the page offers, as Chaptarr names them.
var orders = map[string][2]string{
	"added":  {"added", "DESC"},
	"title":  {"cleanTitle", "ASC"},
	"author": {"authorTitle", "ASC"},
}

func (p *pages) books(ctx context.Context, client *chaptarr.Client, req *pluginv1.HandleHTTPRequest, viewer httproute.Viewer) *pluginv1.HandleHTTPResponse {
	number, err := strconv.Atoi(query(req, "page"))
	if err != nil || number < 1 || number > 100000 {
		number = 1
	}
	order, known := orders[query(req, "sort")]
	if !known {
		order = orders["added"]
	}
	filter := url.Values{"sortKey": {order[0]}, "sortDirection": {order[1]}}
	if query(req, "view") == "downloaded" {
		filter.Set("downloaded", "true")
		filter.Set("includeUnmonitored", "true")
	} else {
		filter.Set("downloaded", "false")
		filter.Set("monitored", "true")
	}
	if format := query(req, "format"); format == audiobook || format == ebook {
		filter.Set("mediaType", format)
	}
	list, err := client.Books(ctx, filter, (number-1)*pageSize, pageSize)
	if err != nil {
		return upstream(err)
	}
	active := p.active(ctx, client)
	// Without it, the list only lacks who added what.
	added, _ := p.s.ledger.recent(ctx)
	rows := []row{}
	for _, b := range list.Records {
		r := describe(b, client.BasePath())
		r.ID, r.Overview = strconv.Itoa(b.ID), ""
		r.setState(b, active)
		for _, a := range added {
			own := a.User == viewer.UserID
			if a.Book != b.ID || !a.counts() || (!own && !viewer.Admin) {
				continue
			}
			r.By, r.Mine, r.Request = a.Name, own, a.ID
			r.Cancel = !b.HasFiles
			break
		}
		rows = append(rows, r)
	}
	return ok(map[string]any{"items": rows, "total": list.Total, "page": number, "per_page": pageSize})
}

type download struct {
	Title   string `json:"title"`
	Author  string `json:"author,omitempty"`
	Release string `json:"release"`
	Format  string `json:"format,omitempty"`
	Cover   string `json:"cover,omitempty"`
	Percent int    `json:"percent"`
	State   string `json:"state"`
	Problem string `json:"problem,omitempty"`
}

func (p *pages) queue(ctx context.Context, client *chaptarr.Client, admin bool) *pluginv1.HandleHTTPResponse {
	items, total, err := client.Queue(ctx)
	if err != nil {
		return upstream(err)
	}
	out := []download{}
	for _, q := range items {
		d := describeDownload(q, client.BasePath())
		if !admin && d.Problem != "" {
			d.Problem = "Needs attention from an admin."
		}
		out = append(out, d)
	}
	return ok(map[string]any{"items": out, "total": total})
}

func percent(q chaptarr.QueueItem) int {
	if q.Size <= 0 {
		return 0
	}
	return min(100, max(0, int(100*(q.Size-q.SizeLeft)/q.Size)))
}

func describeDownload(q chaptarr.QueueItem, base string) download {
	d := download{Title: q.Title, Release: q.Title, State: q.State}
	if q.Book != nil {
		d.Title, d.Format, d.Cover = q.Book.Title, q.Book.MediaType, coverURL(*q.Book, base)
	}
	if q.Author != nil {
		d.Author = q.Author.Name
	}
	d.Percent = percent(q)
	// While a download runs, the client's own status says more ("queued",
	// "paused") than Chaptarr's state, which is always "downloading".
	if d.State == "" || (strings.EqualFold(d.State, "downloading") && q.Status != "") {
		d.State = q.Status
	}
	d.Problem = q.ErrorMessage
	if d.Problem == "" && q.Health != "" && !strings.EqualFold(q.Health, "ok") {
		d.Problem = "Needs attention in Chaptarr."
		for _, m := range q.StatusMessages {
			if len(m.Messages) > 0 {
				d.Problem = m.Messages[0]
				break
			}
		}
	}
	return d
}

func (p *pages) cover(ctx context.Context, client *chaptarr.Client, path string) *pluginv1.HandleHTTPResponse {
	m := coverPath.FindStringSubmatch(path)
	id, _ := strconv.Atoi(m[1])
	data, kind, err := client.Cover(ctx, id, m[2], maxCover)
	if err != nil {
		return fail(http.StatusNotFound, "No cover.")
	}
	res := reply(http.StatusOK, kind, data)
	res.Headers["Cache-Control"] = "private, max-age=86400"
	return res
}

// reply builds an answer that browsers neither store nor reinterpret.
func reply(status int, kind string, body []byte) *pluginv1.HandleHTTPResponse {
	res := &pluginv1.HandleHTTPResponse{StatusCode: int32(status), Body: body, Headers: map[string]string{}}
	res.Headers["Content-Type"] = kind
	res.Headers["Cache-Control"] = "no-store"
	res.Headers["X-Content-Type-Options"] = "nosniff"
	return res
}

func replyJSON(status int, value any) *pluginv1.HandleHTTPResponse {
	body, err := json.Marshal(value)
	if err != nil {
		status, body = http.StatusInternalServerError, []byte(`{"error":{"message":"The answer could not be written."}}`)
	}
	return reply(status, "application/json", body)
}

func ok(value any) *pluginv1.HandleHTTPResponse { return replyJSON(http.StatusOK, value) }

// problem is what the page reads from a refused call.
type problem struct {
	Error struct {
		Message string `json:"message"`
		// N stands for {n} in the message, so the page can translate it.
		N int `json:"n,omitempty"`
	} `json:"error"`
}

func fail(status int, message string) *pluginv1.HandleHTTPResponse {
	return failWith(status, message, 0)
}

func failWith(status int, message string, n int) *pluginv1.HandleHTTPResponse {
	var p problem
	p.Error.Message, p.Error.N = message, n
	return replyJSON(status, p)
}

// sentAsJSON guards the calls that change something. Another website can make
// a browser post a form here, but not JSON, because browsers ask first.
func sentAsJSON(req *pluginv1.HandleHTTPRequest) bool {
	kind, _, err := mime.ParseMediaType(httproute.Header(req, "Content-Type"))
	return err == nil && kind == "application/json"
}

// upstream reports a failed Chaptarr call. Its status is never passed on: a
// 401 from Chaptarr would look like an expired Silo session.
func upstream(err error) *pluginv1.HandleHTTPResponse {
	var refused *chaptarr.StatusError
	if errors.As(err, &refused) && refused.Status >= 400 && refused.Status < 500 && refused.Status != 401 && refused.Status != 403 {
		return fail(http.StatusUnprocessableEntity, err.Error())
	}
	return fail(http.StatusBadGateway, err.Error())
}

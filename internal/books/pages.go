package books

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httproute"

	"github.com/izzseezzs/book-silo-plugin/internal/chaptarr"
)

//go:embed page.html
var pageHTML []byte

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
	if res := p.s.gate.refusal(ctx, viewer, known, page); res != nil {
		return res, nil
	}
	res := p.answer(ctx, req, method, path, page, viewer.Admin)
	// These name the server's address and settings.
	if !viewer.Admin && res.GetStatusCode() >= 500 {
		return fail(int(res.GetStatusCode()), "Chaptarr is not available right now. Try again later."), nil
	}
	return res, nil
}

func (p *pages) answer(ctx context.Context, req *pluginv1.HandleHTTPRequest, method, path string, page, admin bool) *pluginv1.HandleHTTPResponse {
	if page {
		return reply(http.StatusOK, "text/html; charset=utf-8", pageHTML)
	}
	client, found, err := p.s.current()
	if err != nil {
		return fail(http.StatusServiceUnavailable, err.Error())
	}

	switch {
	case method == http.MethodGet && path == "/api/setup":
		return p.setup(ctx, client, admin)
	case method == http.MethodGet && path == "/api/search":
		return p.search(ctx, client, found, query(req, "term"))
	case method == http.MethodGet && path == "/api/books":
		return p.books(ctx, client, query(req, "view"), query(req, "page"))
	case method == http.MethodGet && path == "/api/queue":
		return p.queue(ctx, client, admin)
	case method == http.MethodGet && coverPath.MatchString(path):
		return p.cover(ctx, client, path)
	case method == http.MethodPost && (path == "/api/add" || findPath.MatchString(path)):
		if !sentAsJSON(req) {
			return fail(http.StatusUnsupportedMediaType, "This call must be sent as JSON.")
		}
		if path == "/api/add" {
			return p.add(ctx, client, found, req.GetBody(), admin)
		}
		id, _ := strconv.Atoi(findPath.FindStringSubmatch(path)[1])
		if err := client.SearchBook(ctx, id); err != nil {
			return upstream(err)
		}
		return ok(map[string]any{"started": true})
	}
	return fail(http.StatusNotFound, "Not found.")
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
	out := map[string]target{}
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

func (p *pages) search(ctx context.Context, client *chaptarr.Client, found *results, term string) *pluginv1.HandleHTTPResponse {
	if len(term) < 2 || len(term) > 200 {
		return fail(http.StatusBadRequest, "Enter a title or an author.")
	}
	raws, err := client.Lookup(ctx, term)
	if err != nil {
		return upstream(err)
	}
	rows := []row{}
	for _, raw := range raws {
		var b chaptarr.Book
		if json.Unmarshal(raw, &b) != nil || b.ForeignBookID == "" || b.Title == "" {
			continue
		}
		found.put(b.ForeignBookID, raw)
		r := describe(b, client.BasePath())
		r.ID, r.Format = b.ForeignBookID, ""
		r.Formats = map[string]string{audiobook: copyState(b.LocalAudiobooks), ebook: copyState(b.LocalEbooks)}
		rows = append(rows, r)
	}
	return ok(map[string]any{"items": rows})
}

func (p *pages) add(ctx context.Context, client *chaptarr.Client, found *results, body []byte, admin bool) *pluginv1.HandleHTTPResponse {
	var in struct {
		ID     string `json:"id"`
		Format string `json:"format"`
	}
	if json.Unmarshal(body, &in) != nil || in.ID == "" || (in.Format != audiobook && in.Format != ebook) {
		return fail(http.StatusBadRequest, "Choose a book and a format.")
	}
	raw, known := found.get(in.ID)
	if !known {
		return fail(http.StatusConflict, "This search is too old. Search again and then add the book.")
	}
	folders, err := client.RootFolders(ctx)
	if err != nil {
		return upstream(err)
	}
	t := targetFor(in.Format, folders)
	if t.Problem != "" {
		return fail(http.StatusConflict, t.problemFor(in.Format, admin))
	}
	payload, err := addPayload(raw, in.Format, t)
	if err != nil {
		return fail(http.StatusUnprocessableEntity, err.Error())
	}
	_, pending, err := client.AddBook(ctx, in.Format, payload)
	if err != nil {
		return upstream(err)
	}
	return ok(map[string]any{"added": true, "pending": pending})
}

func (p *pages) books(ctx context.Context, client *chaptarr.Client, view, page string) *pluginv1.HandleHTTPResponse {
	number, err := strconv.Atoi(page)
	if err != nil || number < 1 || number > 100000 {
		number = 1
	}
	filter := url.Values{"monitored": {"true"}, "missing": {"true"}}
	if view == "downloaded" {
		filter = url.Values{"downloaded": {"true"}}
	}
	list, err := client.Books(ctx, filter, (number-1)*pageSize, pageSize)
	if err != nil {
		return upstream(err)
	}
	rows := []row{}
	for _, b := range list.Records {
		r := describe(b, client.BasePath())
		r.ID, r.Overview, r.State = strconv.Itoa(b.ID), "", "wanted"
		if b.HasFiles || view == "downloaded" {
			r.State = "downloaded"
		} else if b.Grabbed {
			r.State = "grabbed"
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

func describeDownload(q chaptarr.QueueItem, base string) download {
	d := download{Title: q.Title, Release: q.Title, State: q.State}
	if q.Book != nil {
		d.Title, d.Format, d.Cover = q.Book.Title, q.Book.MediaType, coverURL(*q.Book, base)
	}
	if q.Author != nil {
		d.Author = q.Author.Name
	}
	if q.Size > 0 {
		d.Percent = min(100, max(0, int(100*(q.Size-q.SizeLeft)/q.Size)))
	}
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
	} `json:"error"`
}

func fail(status int, message string) *pluginv1.HandleHTTPResponse {
	var p problem
	p.Error.Message = message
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

package books

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httproute"

	"github.com/izzseezzs/book-silo-plugin/internal/chaptarr"
)

const (
	maxListed = 200
	// Requests without a book that are looked up again in one call.
	maxLookups = 3
)

var (
	cancelPath = regexp.MustCompile(`^/api/cancel/([0-9]{4}-[0-9]{2}-[0-9a-f]{16})$`)
	// The IDs Chaptarr finds in its own database without searching for text.
	workID = regexp.MustCompile(`^(gr|hc|ol|gb):[A-Za-z0-9_-]+$`)
)

const noStore = "Silo could not read who added what. Try again in a moment."

func (p *pages) add(ctx context.Context, client *chaptarr.Client, found *results, body []byte, viewer httproute.Viewer) *pluginv1.HandleHTTPResponse {
	var in struct {
		ID     string `json:"id"`
		Format string `json:"format"`
	}
	if json.Unmarshal(body, &in) != nil || in.ID == "" || (in.Format != audiobook && in.Format != ebook) {
		return fail(http.StatusBadRequest, "Choose a book and a format.")
	}
	raw, known := found.get(viewer.UserID, in.ID)
	if !known {
		return fail(http.StatusConflict, "This search is too old. Search again and then add the book.")
	}
	var b chaptarr.Book
	_ = json.Unmarshal(raw, &b)
	copies := b.LocalAudiobooks
	if in.Format == ebook {
		copies = b.LocalEbooks
	}
	if copyState(copies) != "" {
		return fail(http.StatusConflict, "Chaptarr already has this book.")
	}
	if res := p.tooFast(p.s.actions, viewer); res != nil {
		return res
	}
	folders, err := client.RootFolders(ctx)
	if err != nil {
		return upstream(err)
	}
	t := targetFor(in.Format, folders)
	if t.Problem != "" {
		return fail(http.StatusConflict, t.problemFor(in.Format, viewer.Admin))
	}
	payload, err := addPayload(raw, in.Format, t)
	if err != nil {
		return fail(http.StatusUnprocessableEntity, err.Error())
	}

	shown := describe(b, client.BasePath())
	limit := p.s.monthly()
	if viewer.Admin {
		limit = 0
	}
	r, err := p.s.ledger.reserve(ctx, request{User: viewer.UserID, Name: viewer.UserName, Work: in.ID, Format: in.Format,
		Title: clip(shown.Title, 200), Author: clip(shown.Author, 100), Cover: clip(shown.Cover, 400)}, limit)
	switch {
	case errors.Is(err, errMonthFull):
		return failWith(http.StatusTooManyRequests, "You have added {n} books this month, which is the limit. It starts over on the 1st.", limit)
	case errors.Is(err, errRepeated):
		return fail(http.StatusConflict, "Someone just added this book.")
	case err != nil:
		return fail(http.StatusServiceUnavailable, noStore)
	}

	book, pending, err := client.AddBook(ctx, in.Format, payload)
	// The add may have used up its time, and the outcome must still be saved.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err != nil && !errors.Is(err, chaptarr.ErrTimeout) {
		_ = p.s.ledger.edit(ctx, []string{r.ID}, func(r *request) { r.Failed = true })
		return upstream(err)
	}
	// After a timeout Chaptarr may still add the book. It is looked up later.
	_ = p.s.ledger.edit(ctx, []string{r.ID}, func(r *request) { r.Book, r.Pending = book.ID, pending })
	return ok(map[string]any{"added": true, "pending": book.ID == 0})
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// tooFast refuses an account that does something too often. Admins may.
func (p *pages) tooFast(l *limiter, viewer httproute.Viewer) *pluginv1.HandleHTTPResponse {
	if viewer.Admin {
		return nil
	}
	if wait := l.take(viewer.UserID, time.Now()); wait > 0 {
		return failWith(http.StatusTooManyRequests, "That was a bit fast. Try again in {n} seconds.", wait)
	}
	return nil
}

// settle finds out what became of requests that had no book yet.
func (p *pages) settle(ctx context.Context, client *chaptarr.Client, list []request) {
	var waiting map[int]string
	looked := 0
	for i := range list {
		r := &list[i]
		if r.Book != 0 || !r.counts() || time.Since(r.At) < time.Minute {
			continue
		}
		if r.Pending != 0 {
			if waiting == nil {
				var err error
				if waiting, err = client.PendingImports(ctx); err != nil {
					return
				}
			}
			switch strings.ToLower(waiting[r.Pending]) {
			case "pending", "inprogress", "retrying":
				continue
			}
		}
		if looked == maxLookups {
			continue
		}
		looked++
		book, err := findCopy(ctx, client, r.Work, r.Format)
		if err != nil {
			continue
		}
		if book == 0 && time.Since(r.At) < giveUpAfter {
			continue
		}
		r.Book, r.Failed = book, book == 0
		_ = p.s.ledger.edit(ctx, []string{r.ID}, func(saved *request) { saved.Book, saved.Failed = r.Book, r.Failed })
	}
}

// findCopy returns Chaptarr's ID for a book it tracks, or 0.
func findCopy(ctx context.Context, client *chaptarr.Client, work, format string) (int, error) {
	if !workID.MatchString(work) {
		return 0, nil
	}
	raws, err := client.Lookup(ctx, work)
	if err != nil {
		return 0, err
	}
	for _, raw := range raws {
		var b chaptarr.Book
		if json.Unmarshal(raw, &b) != nil {
			continue
		}
		copies := b.LocalAudiobooks
		if format == ebook {
			copies = b.LocalEbooks
		}
		for _, c := range copies {
			if c.Monitored || c.HasFiles {
				return c.ID, nil
			}
		}
	}
	return 0, nil
}

// mine lists what the visitor added, and for admins what everyone added.
func (p *pages) mine(ctx context.Context, client *chaptarr.Client, viewer httproute.Viewer) *pluginv1.HandleHTTPResponse {
	all, err := p.s.ledger.recent(ctx)
	if err != nil {
		return fail(http.StatusServiceUnavailable, noStore)
	}
	list := []request{}
	for _, r := range all {
		if !r.Cancelled && (viewer.Admin || r.User == viewer.UserID) && len(list) < maxListed {
			list = append(list, r)
		}
	}
	p.settle(ctx, client, list)

	ids := []int{}
	for _, r := range list {
		if r.Book != 0 && !slices.Contains(ids, r.Book) {
			ids = append(ids, r.Book)
		}
	}
	books, err := client.BooksByID(ctx, ids)
	if err != nil {
		return upstream(err)
	}
	active := p.active(ctx, client)
	rows, news := []row{}, 0
	for _, r := range list {
		out := row{ID: strconv.Itoa(r.Book), Title: r.Title, Author: r.Author, Cover: r.Cover, Format: r.Format, Request: r.ID, State: "waiting"}
		if b, known := books[r.Book]; known {
			out = describe(b, client.BasePath())
			out.ID, out.Overview, out.Request, out.Format = strconv.Itoa(b.ID), "", r.ID, r.Format
			if out.Author == "" {
				out.Author = r.Author
			}
			if out.Cover == "" {
				out.Cover = r.Cover
			}
			out.setState(b, active)
			if !b.Monitored && !b.HasFiles {
				out.State = "stopped"
			}
		} else if r.Failed {
			out.State = "failed"
		} else if r.Book != 0 {
			out.State = "stopped"
		}
		own := r.User == viewer.UserID
		out.By, out.Mine = r.Name, own
		if own && out.State == "downloaded" && !r.Seen {
			out.New = true
			news++
		}
		out.Cancel = r.Book != 0 && (out.State == "wanted" || out.State == "downloading")
		rows = append(rows, out)
	}
	answer := map[string]any{"items": rows, "new": news}
	if limit := p.s.monthly(); !viewer.Admin && limit > 0 {
		month := p.s.ledger.now().UTC().Format("2006-01")
		n := 0
		for _, r := range all {
			if r.User == viewer.UserID && r.counts() && strings.HasPrefix(r.ID, month) {
				n++
			}
		}
		answer["limit"], answer["used"] = limit, n
	}
	return ok(answer)
}

func (p *pages) seen(ctx context.Context, body []byte, viewer httproute.Viewer) *pluginv1.HandleHTTPResponse {
	var in struct {
		IDs []string `json:"ids"`
	}
	if json.Unmarshal(body, &in) != nil || len(in.IDs) > maxListed {
		return fail(http.StatusBadRequest, "Not found.")
	}
	err := p.s.ledger.edit(ctx, in.IDs, func(r *request) {
		if r.User == viewer.UserID {
			r.Seen = true
		}
	})
	if err != nil {
		return fail(http.StatusServiceUnavailable, noStore)
	}
	return ok(map[string]any{})
}

// cancel stops looking for a book the visitor added. The book stays in
// Chaptarr, unmonitored. Nothing that has been downloaded is removed.
func (p *pages) cancel(ctx context.Context, client *chaptarr.Client, id string, viewer httproute.Viewer) *pluginv1.HandleHTTPResponse {
	all, err := p.s.ledger.recent(ctx)
	if err != nil {
		return fail(http.StatusServiceUnavailable, noStore)
	}
	at := slices.IndexFunc(all, func(r request) bool { return r.ID == id && r.counts() && (viewer.Admin || r.User == viewer.UserID) })
	if at < 0 {
		return fail(http.StatusNotFound, "Not found.")
	}
	r := all[at]
	if r.Book == 0 {
		return fail(http.StatusConflict, "Chaptarr is still fetching this book's details. You can cancel when that is done.")
	}
	books, err := client.BooksByID(ctx, []int{r.Book})
	if err != nil {
		return upstream(err)
	}
	if books[r.Book].HasFiles {
		return fail(http.StatusConflict, "This book is already downloaded.")
	}
	shared := slices.ContainsFunc(all, func(o request) bool { return o.ID != r.ID && o.Book == r.Book && o.User != r.User && o.counts() })
	running := false
	if _, exists := books[r.Book]; exists && !shared {
		queue, _, err := client.Queue(ctx)
		if err != nil {
			return upstream(err)
		}
		if err := client.Unmonitor(ctx, r.Book); err != nil {
			return upstream(err)
		}
		for _, q := range queue {
			if q.BookID != r.Book {
				continue
			}
			// One download can hold several books.
			others := slices.ContainsFunc(queue, func(o chaptarr.QueueItem) bool {
				return o.DownloadID != "" && o.DownloadID == q.DownloadID && o.BookID != r.Book
			})
			running = running || others || client.RemoveDownload(ctx, q.ID) != nil
		}
	}
	if err := p.s.ledger.edit(ctx, []string{r.ID}, func(r *request) { r.Cancelled = true }); err != nil {
		return fail(http.StatusServiceUnavailable, noStore)
	}
	return ok(map[string]any{"cancelled": true, "running": running})
}

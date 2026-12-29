// Package chaptarr is a small client for the parts of Chaptarr's v1 API the
// plugin uses.
package chaptarr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// maxJSON caps one API answer. Only a very long history comes near it.
const maxJSON = 64 << 20

// ErrNotConfigured means the plugin settings lack a URL or an API key.
var ErrNotConfigured = errors.New("Add the Chaptarr URL and API key in the plugin settings.")

// ErrTimeout means Chaptarr did not answer in time. It may still finish what
// it was asked to do.
var ErrTimeout = errors.New("Chaptarr took too long to answer. Try again.")

// StatusError is an answer from Chaptarr with an error status.
type StatusError struct {
	Status  int
	Message string
}

func (e *StatusError) Error() string {
	switch e.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return "Chaptarr did not accept the API key."
	}
	if e.Message != "" {
		return "Chaptarr: " + e.Message
	}
	return fmt.Sprintf("Chaptarr answered with HTTP %d.", e.Status)
}

// Client talks to one Chaptarr server.
type Client struct {
	base string
	key  string
	http *http.Client
}

// New returns a client, or ErrNotConfigured or a readable error for a URL that
// cannot work.
func New(base, key string) (*Client, error) {
	base, key = strings.TrimRight(strings.TrimSpace(base), "/"), strings.TrimSpace(key)
	if base == "" || key == "" {
		return nil, ErrNotConfigured
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("The Chaptarr URL must start with http:// or https://.")
	}
	return &Client{base: base, key: key, http: &http.Client{
		Timeout: 2 * time.Minute,
		// A redirect would carry the API key to wherever it points.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// BasePath is the path part of the server URL, for servers under a URL base.
func (c *Client) BasePath() string {
	u, err := url.Parse(c.base)
	if err != nil {
		return ""
	}
	return strings.TrimRight(u.Path, "/")
}

func (c *Client) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return nil, errors.New("The Chaptarr URL in the plugin settings is not valid.")
	}
	req.Header.Set("X-Api-Key", c.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		var timeout interface{ Timeout() bool }
		if ctx.Err() != nil || (errors.As(err, &timeout) && timeout.Timeout()) {
			return nil, ErrTimeout
		}
		return nil, fmt.Errorf("Could not reach Chaptarr at %s.", req.URL.Host)
	}
	return res, nil
}

func (c *Client) call(ctx context.Context, method, path string, body, out any) error {
	res, err := c.do(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxJSON+1))
	if err != nil {
		return errors.New("Chaptarr's answer was cut off. Try again.")
	}
	if len(data) > maxJSON {
		return errors.New("Chaptarr's answer was too large.")
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return &StatusError{Status: res.StatusCode, Message: errorMessage(data)}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return errors.New("That address did not answer like Chaptarr does. Check the URL.")
	}
	return nil
}

// errorMessage reads the two error shapes Chaptarr uses: an object with a
// message, and a list of validation failures.
func errorMessage(data []byte) string {
	var one struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &one) == nil && one.Message != "" {
		return clip(one.Message)
	}
	var list []struct {
		ErrorMessage string `json:"errorMessage"`
	}
	if json.Unmarshal(data, &list) == nil && len(list) > 0 {
		return clip(list[0].ErrorMessage)
	}
	return ""
}

func clip(s string) string {
	if r := []rune(s); len(r) > 300 {
		return string(r[:300]) + "…"
	}
	return s
}

// Status is Chaptarr's identity.
type Status struct {
	AppName string `json:"appName"`
	Version string `json:"version"`
}

func (c *Client) Status(ctx context.Context) (Status, error) {
	var s Status
	err := c.call(ctx, http.MethodGet, "/api/v1/system/status", nil, &s)
	return s, err
}

// RootFolder is a library folder with the defaults for books added to it.
type RootFolder struct {
	Path                       string `json:"path"`
	Accessible                 bool   `json:"accessible"`
	FreeSpace                  *int64 `json:"freeSpace"`
	DefaultAudiobook           bool   `json:"isEffectiveDefaultAudiobook"`
	DefaultEbook               bool   `json:"isEffectiveDefaultEbook"`
	AudiobookQualityProfileID  *int   `json:"audiobookQualityProfileId"`
	AudiobookMetadataProfileID *int   `json:"audiobookMetadataProfileId"`
	EbookQualityProfileID      *int   `json:"ebookQualityProfileId"`
	EbookMetadataProfileID     *int   `json:"ebookMetadataProfileId"`
}

func (c *Client) RootFolders(ctx context.Context) ([]RootFolder, error) {
	var out []RootFolder
	err := c.call(ctx, http.MethodGet, "/api/v1/rootfolder", nil, &out)
	return out, err
}

type QualityProfile struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

func (c *Client) QualityProfiles(ctx context.Context) ([]QualityProfile, error) {
	var out []QualityProfile
	err := c.call(ctx, http.MethodGet, "/api/v1/qualityprofile", nil, &out)
	return out, err
}

// Lookup searches Chaptarr's metadata providers. The results stay raw because
// adding a book sends the whole result back.
func (c *Client) Lookup(ctx context.Context, term string) ([]json.RawMessage, error) {
	var out []json.RawMessage
	err := c.call(ctx, http.MethodGet, "/api/v1/book/lookup?"+url.Values{"term": {term}}.Encode(), nil, &out)
	return out, err
}

// Copy is a book Chaptarr already tracks in one format.
type Copy struct {
	ID        int  `json:"id"`
	Monitored bool `json:"monitored"`
	HasFiles  bool `json:"hasFiles"`
}

type Image struct {
	URL       string `json:"url"`
	RemoteURL string `json:"remoteUrl"`
	CoverType string `json:"coverType"`
}

type Author struct {
	Name string `json:"authorName"`
}

// Book is the part of a book resource the page shows.
type Book struct {
	ID              int        `json:"id"`
	Title           string     `json:"title"`
	SeriesTitle     string     `json:"seriesTitle"`
	Overview        string     `json:"overview"`
	ForeignBookID   string     `json:"foreignBookId"`
	MediaType       string     `json:"mediaType"`
	Monitored       bool       `json:"monitored"`
	HasFiles        bool       `json:"hasFiles"`
	ReleaseDate     *time.Time `json:"releaseDate"`
	Author          *Author    `json:"author"`
	Images          []Image    `json:"images"`
	RemoteCover     string     `json:"remoteCover"`
	NarratorNames   []string   `json:"narratorNames"`
	LocalAudiobooks []Copy     `json:"localAudiobookBooks"`
	LocalEbooks     []Copy     `json:"localEbookBooks"`
}

// AddBook adds one format of a book. While Chaptarr still waits for the book's
// metadata, the book has no ID and pending is the entry in its waiting list.
func (c *Client) AddBook(ctx context.Context, mediaType string, payload map[string]any) (book Book, pending int, err error) {
	var out struct {
		Book
		PendingID int `json:"pendingId"`
	}
	err = c.call(ctx, http.MethodPost, "/api/v1/book?"+url.Values{"mediaType": {mediaType}}.Encode(), payload, &out)
	return out.Book, out.PendingID, err
}

// PendingImports returns the status of each entry in the waiting list.
func (c *Client) PendingImports(ctx context.Context) (map[int]string, error) {
	var list []struct {
		ID     int    `json:"id"`
		Status string `json:"overallStatus"`
	}
	err := c.call(ctx, http.MethodGet, "/api/v1/pendingauthorimport", nil, &list)
	out := map[int]string{}
	for _, r := range list {
		out[r.ID] = r.Status
	}
	return out, err
}

// BooksByID returns the books that exist, by ID.
func (c *Client) BooksByID(ctx context.Context, ids []int) (map[int]Book, error) {
	out := map[int]Book{}
	if len(ids) == 0 {
		return out, nil
	}
	q := url.Values{}
	for _, id := range ids {
		q.Add("bookIds", strconv.Itoa(id))
	}
	var list []Book
	err := c.call(ctx, http.MethodGet, "/api/v1/book?"+q.Encode(), nil, &list)
	var refused *StatusError
	if errors.As(err, &refused) && refused.Status != http.StatusUnauthorized && refused.Status != http.StatusForbidden {
		// Chaptarr refuses the whole list when one book is gone.
		if len(ids) == 1 {
			var b Book
			err = c.call(ctx, http.MethodGet, fmt.Sprintf("/api/v1/book/%d", ids[0]), nil, &b)
			if errors.As(err, &refused) && refused.Status == http.StatusNotFound {
				return out, nil
			}
			list = []Book{b}
		} else {
			half := len(ids) / 2
			first, err := c.BooksByID(ctx, ids[:half])
			if err != nil {
				return nil, err
			}
			second, err := c.BooksByID(ctx, ids[half:])
			if err != nil {
				return nil, err
			}
			maps.Copy(first, second)
			return first, nil
		}
	}
	if err != nil {
		return nil, err
	}
	for _, b := range list {
		out[b.ID] = b
	}
	return out, nil
}

// Unmonitor makes Chaptarr stop looking for a book.
func (c *Client) Unmonitor(ctx context.Context, id int) error {
	return c.call(ctx, http.MethodPut, "/api/v1/book/monitor", map[string]any{"bookIds": []int{id}, "monitored": false}, nil)
}

// RemoveDownload stops a download and removes it from the download client.
func (c *Client) RemoveDownload(ctx context.Context, queueID int) error {
	return c.call(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/queue/%d?removeFromClient=true&blocklist=false&skipRedownload=true", queueID), nil, nil)
}

// SearchBook has Chaptarr look for a release of a book it tracks. It leaves
// out books that are not monitored.
func (c *Client) SearchBook(ctx context.Context, id int) error {
	return c.call(ctx, http.MethodPost, "/api/v1/command", map[string]any{"name": "BookSearch", "bookIds": []int{id}, "monitoredOnly": true}, nil)
}

type BookPage struct {
	Records []Book `json:"records"`
	Total   int    `json:"totalCount"`
}

func (c *Client) Books(ctx context.Context, filter url.Values, offset, size int) (BookPage, error) {
	q := url.Values{"offset": {strconv.Itoa(offset)}, "pageSize": {strconv.Itoa(size)}, "include": {"author"}}
	for k, v := range filter {
		q[k] = v
	}
	var out BookPage
	err := c.call(ctx, http.MethodGet, "/api/v1/book/paged?"+q.Encode(), nil, &out)
	return out, err
}

type QueueItem struct {
	ID             int     `json:"id"`
	BookID         int     `json:"bookId"`
	DownloadID     string  `json:"downloadId"`
	Title          string  `json:"title"`
	Size           float64 `json:"size"`
	SizeLeft       float64 `json:"sizeleft"`
	Status         string  `json:"status"`
	State          string  `json:"trackedDownloadState"`
	Health         string  `json:"trackedDownloadStatus"`
	ErrorMessage   string  `json:"errorMessage"`
	Client         string  `json:"downloadClient"`
	Book           *Book   `json:"book"`
	Author         *Author `json:"author"`
	StatusMessages []struct {
		Messages []string `json:"messages"`
	} `json:"statusMessages"`
}

func (c *Client) Queue(ctx context.Context) ([]QueueItem, int, error) {
	var out struct {
		Total   int         `json:"totalRecords"`
		Records []QueueItem `json:"records"`
	}
	err := c.call(ctx, http.MethodGet, "/api/v1/queue?page=1&pageSize=200&includeAuthor=true&includeBook=true&includeUnknownAuthorItems=true", nil, &out)
	return out.Records, out.Total, err
}

// Event is one history record. Go matches the data keys without regard to
// case, which covers how Chaptarr spells them.
type Event struct {
	ID   int       `json:"id"`
	Type string    `json:"eventType"`
	Date time.Time `json:"date"`
	// SourceTitle is the deleted file in a "bookFileDeleted" record.
	SourceTitle string `json:"sourceTitle"`
	Data        struct {
		ImportedPath string `json:"importedPath"`
		Path         string `json:"path"`
		SourcePath   string `json:"sourcePath"`
	} `json:"data"`
}

// NewestEvent returns the latest history record, or false when there is none.
func (c *Client) NewestEvent(ctx context.Context) (Event, bool, error) {
	var out struct {
		Records []Event `json:"records"`
	}
	err := c.call(ctx, http.MethodGet, "/api/v1/history?page=1&pageSize=1&sortKey=date&sortDirection=descending", nil, &out)
	if err != nil || len(out.Records) == 0 {
		return Event{}, false, err
	}
	return out.Records[0], true, nil
}

func (c *Client) EventsSince(ctx context.Context, since time.Time) ([]Event, error) {
	var out []Event
	err := c.call(ctx, http.MethodGet, "/api/v1/history/since?"+url.Values{"date": {since.UTC().Format(time.RFC3339)}}.Encode(), nil, &out)
	return out, err
}

// Cover fetches the stored cover of a book. It uses the API address, because
// with a login set up Chaptarr's own /MediaCover pages refuse the API key.
func (c *Client) Cover(ctx context.Context, bookID int, file string, limit int64) ([]byte, string, error) {
	res, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/mediacover/Books/%d/%s", bookID, url.PathEscape(file)), nil)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	kind := res.Header.Get("Content-Type")
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(kind, "image/") || strings.HasPrefix(kind, "image/svg") {
		return nil, "", errors.New("No cover.")
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, "", errors.New("No cover.")
	}
	return data, kind, nil
}

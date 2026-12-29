package books

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/izzseezzs/book-silo-plugin/internal/chaptarr"
)

const (
	audiobook = "audiobook"
	ebook     = "ebook"
)

// target is where books of one format go: Chaptarr's default root folder for
// it, with that folder's profiles.
type target struct {
	Path              string `json:"path"`
	QualityProfile    string `json:"quality_profile"`
	FreeSpace         *int64 `json:"free_space,omitempty"`
	Problem           string `json:"problem,omitempty"`
	qualityProfileID  int
	metadataProfileID int
}

// problemFor leaves out folder names for visitors who are not admins.
func (t target) problemFor(format string, admin bool) string {
	if admin || t.Problem == "" {
		return t.Problem
	}
	return "Adding " + format + "s is not set up yet. Ask an admin."
}

func targetFor(format string, folders []chaptarr.RootFolder) target {
	for _, f := range folders {
		isDefault, quality, metadata := f.DefaultAudiobook, f.AudiobookQualityProfileID, f.AudiobookMetadataProfileID
		if format == ebook {
			isDefault, quality, metadata = f.DefaultEbook, f.EbookQualityProfileID, f.EbookMetadataProfileID
		}
		if !isDefault {
			continue
		}
		t := target{Path: f.Path, FreeSpace: f.FreeSpace}
		switch {
		case quality == nil || *quality == 0 || metadata == nil || *metadata == 0:
			t.Problem = fmt.Sprintf("Set default quality and metadata profiles for %s in Chaptarr.", f.Path)
		case !f.Accessible:
			t.Problem = fmt.Sprintf("Chaptarr cannot open %s.", f.Path)
		default:
			t.qualityProfileID, t.metadataProfileID = *quality, *metadata
		}
		return t
	}
	return target{Problem: fmt.Sprintf("Chaptarr has no default root folder for %ss.", format)}
}

// addPayload turns a lookup result into the body that adds only that book.
//
// "specificBook" keeps the author's other books unmonitored. New authors get
// no monitoring of future books. Chaptarr keeps these settings unchanged for
// an author that already has them.
func addPayload(raw json.RawMessage, format string, t target) (map[string]any, error) {
	var book map[string]any
	if err := json.Unmarshal(raw, &book); err != nil {
		return nil, errors.New("Chaptarr's search result could not be read.")
	}
	author, _ := book["author"].(map[string]any)
	id, _ := book["foreignBookId"].(string)
	if author == nil || id == "" {
		return nil, errors.New("This result has no author or book ID, so Chaptarr cannot add it.")
	}
	book["id"] = 0
	book["localBookId"] = nil
	book["mediaType"] = format
	book["monitored"] = true
	book["audiobookMonitored"] = format == audiobook
	book["ebookMonitored"] = format == ebook
	book["addOptions"] = map[string]any{"addType": "automatic", "searchForNewBook": true}
	author["addOptions"] = map[string]any{
		"monitor":               "specificBook",
		"booksToMonitor":        []string{id},
		"searchForMissingBooks": false,
	}
	author[format+"QualityProfileId"] = t.qualityProfileID
	author[format+"MetadataProfileId"] = t.metadataProfileID
	author[format+"RootFolderPath"] = t.Path
	author[format+"Monitored"] = true
	author[format+"MonitorNewItems"] = "none"

	// Chaptarr needs one monitored edition.
	editions, _ := book["editions"].([]any)
	for _, e := range editions {
		if m, ok := e.(map[string]any); ok && m["monitored"] == true {
			return book, nil
		}
	}
	if len(editions) > 0 {
		if m, ok := editions[0].(map[string]any); ok {
			m["monitored"] = true
			return book, nil
		}
	}
	book["editions"] = []any{map[string]any{"monitored": true, "manualAdd": false, "title": book["title"]}}
	return book, nil
}

// results remembers each account's recent lookup results, so adding a book
// sends Chaptarr the result the visitor saw without the browser handling it.
type results struct {
	mu    sync.Mutex
	items map[int]map[string]result
}

type result struct {
	raw json.RawMessage
	at  time.Time
}

const (
	resultLife = time.Hour
	// For one account.
	maxResults = 200
)

func newResults() *results { return &results{items: map[int]map[string]result{}} }

func (r *results) put(user int, id string, raw json.RawMessage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for u, own := range r.items {
		for k, v := range own {
			if now.Sub(v.at) > resultLife {
				delete(own, k)
			}
		}
		if len(own) == 0 {
			delete(r.items, u)
		}
	}
	own := r.items[user]
	if own == nil {
		own = map[string]result{}
		r.items[user] = own
	}
	if _, again := own[id]; !again && len(own) >= maxResults {
		oldest := ""
		for k, v := range own {
			if oldest == "" || v.at.Before(own[oldest].at) {
				oldest = k
			}
		}
		delete(own, oldest)
	}
	own[id] = result{raw: raw, at: now}
}

func (r *results) get(user int, id string) (json.RawMessage, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.items[user][id]
	if !ok || time.Since(v.at) > resultLife {
		return nil, false
	}
	return v.raw, true
}

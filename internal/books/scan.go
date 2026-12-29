package books

import (
	"context"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/izzseezzs/book-silo-plugin/internal/chaptarr"
)

type scans struct {
	pluginv1.UnimplementedScanSourceServer
	s *Server
}

// marker is the last history record handled, written "<RFC3339>|<id>".
type marker struct {
	date time.Time
	id   int
}

func (m marker) String() string {
	return m.date.UTC().Format(time.RFC3339) + "|" + strconv.Itoa(m.id)
}

func parseMarker(s string) (marker, bool) {
	date, id, found := strings.Cut(s, "|")
	if !found {
		return marker{}, false
	}
	t, err := time.Parse(time.RFC3339, date)
	n, err2 := strconv.Atoi(id)
	return marker{date: t, id: n}, err == nil && err2 == nil
}

// PollChanges returns the folders Chaptarr imported books into since the last
// poll. The first poll starts from now.
func (p *scans) PollChanges(ctx context.Context, req *pluginv1.PollChangesRequest) (*pluginv1.PollChangesResponse, error) {
	client, _, err := p.s.current()
	if err != nil {
		return nil, err
	}
	since, valid := parseMarker(req.GetMarker())
	if !valid {
		newest, found, err := client.NewestEvent(ctx)
		if err != nil {
			return nil, err
		}
		start := marker{date: time.Now()}
		if found {
			start = marker{date: newest.Date, id: newest.ID}
		}
		return &pluginv1.PollChangesResponse{NextMarker: start.String()}, nil
	}

	// Ask from slightly earlier, because dates in the marker are whole seconds.
	events, err := client.EventsSince(ctx, since.date.Add(-time.Minute))
	if err != nil {
		return nil, err
	}
	folders, err := client.RootFolders(ctx)
	if err != nil {
		return nil, fmt.Errorf("read root folders: %w", err)
	}
	changes, next := changesFrom(events, since, folders)
	return &pluginv1.PollChangesResponse{Changes: changes, NextMarker: next.String()}, nil
}

func changesFrom(events []chaptarr.Event, since marker, folders []chaptarr.RootFolder) ([]*pluginv1.ScanSourceChange, marker) {
	roots := map[string]bool{}
	for _, f := range folders {
		roots[clean(f.Path)] = true
	}
	next := since
	seen := map[string]bool{}
	var out []*pluginv1.ScanSourceChange
	report := func(name string, scope pluginv1.ScanSourceChangeScope) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		out = append(out, &pluginv1.ScanSourceChange{SourcePath: name, Scope: scope})
	}
	// folder scans a book's whole folder, since an audiobook is often many
	// files. A file placed directly in a root folder is scanned by itself.
	folder := func(file string) {
		if file == "" {
			return
		}
		file = clean(file)
		if dir := path.Dir(file); dir != "/" && dir != "." && !roots[dir] {
			report(dir, pluginv1.ScanSourceChangeScope_SCAN_SOURCE_CHANGE_SCOPE_SUBTREE)
			return
		}
		report(file, pluginv1.ScanSourceChangeScope_SCAN_SOURCE_CHANGE_SCOPE_FILE)
	}

	for _, e := range events {
		// A higher ID is newer. The date also counts, in case Chaptarr's
		// database was reset and its IDs started over.
		if e.ID <= since.id && !e.Date.After(since.date.Add(time.Second)) {
			continue
		}
		if e.ID > next.id || e.Date.After(next.date.Add(time.Second)) {
			next = marker{date: e.Date, id: e.ID}
		}
		switch e.Type {
		case "bookFileImported", "bookFileConverted":
			folder(e.Data.ImportedPath)
		case "bookFileDeleted":
			// Silo then marks what is gone from that folder as missing.
			if strings.HasPrefix(clean(e.SourceTitle), "/") {
				folder(e.SourceTitle)
			}
		case "bookFileRenamed":
			folder(e.Data.Path)
			// The old file, so Silo marks it as gone.
			if e.Data.SourcePath != "" {
				report(clean(e.Data.SourcePath), pluginv1.ScanSourceChangeScope_SCAN_SOURCE_CHANGE_SCOPE_FILE)
			}
		}
	}
	return out, next
}

func clean(p string) string { return path.Clean(strings.ReplaceAll(p, `\`, "/")) }

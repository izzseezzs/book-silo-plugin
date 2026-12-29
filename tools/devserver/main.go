// Command devserver serves the page without Silo, for development. It treats
// every visitor as an admin by default, so it only listens on the address given.
// Who added what is kept in memory.
//
//	CHAPTARR_URL=http://… CHAPTARR_KEY=… go run ./tools/devserver -listen 127.0.0.1:9000
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/izzseezzs/book-silo-plugin/internal/books"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:9000", "address to listen on")
	role := flag.String("role", "admin", "admin or user")
	flag.Parse()
	value, err := structpb.NewStruct(map[string]any{"url": os.Getenv("CHAPTARR_URL"), "api_key": os.Getenv("CHAPTARR_KEY")})
	if err != nil {
		log.Fatal(err)
	}
	s := books.NewForDevelopment()
	s.Configure([]*pluginv1.ConfigEntry{{Key: "chaptarr", Value: value}})
	pages := s.Pages()
	// Shows what the Autoscan source would report after ?marker=….
	http.HandleFunc("/dev/poll", func(w http.ResponseWriter, r *http.Request) {
		res, err := s.Scans().PollChanges(r.Context(), &pluginv1.PollChangesRequest{Marker: r.URL.Query().Get("marker")})
		_, _ = fmt.Fprintln(w, res, err)
	})
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		q := map[string]any{}
		for k, v := range r.URL.Query() {
			q[k] = v[0]
		}
		fields, err := structpb.NewStruct(q)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		res, err := pages.Handle(r.Context(), &pluginv1.HandleHTTPRequest{
			Method: r.Method, Path: r.URL.Path, Body: body, Query: fields,
			Headers: map[string]string{"X-Silo-User-Id": "1", "X-Silo-User-Role": *role, "X-Silo-User-Name": *role, "Accept-Language": r.Header.Get("Accept-Language"), "Content-Type": r.Header.Get("Content-Type")},
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for k, v := range res.GetHeaders() {
			w.Header().Set(k, v)
		}
		w.WriteHeader(int(res.GetStatusCode()))
		_, _ = w.Write(res.GetBody())
	})
	log.Fatal(http.ListenAndServe(*listen, nil))
}

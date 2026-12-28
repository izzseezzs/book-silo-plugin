// Command silo-chaptarr puts Chaptarr inside Silo: a page to find and
// add audiobooks and ebooks, and an Autoscan source that has Silo scan what
// Chaptarr imports.
package main

import (
	"context"
	_ "embed"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	sdkruntime "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"

	"github.com/izzseezzs/book-silo-plugin/internal/books"
)

//go:embed manifest.json
var manifestJSON []byte

// version is set by build.sh.
var version = "0.4.2"

func main() {
	s := books.New()
	sdkruntime.ServeManifestWithOptions(manifestJSON, version,
		sdkruntime.CapabilityServers{HttpRoutes: s.Pages(), ScanSource: s.Scans()},
		sdkruntime.WithConfigure(func(_ context.Context, entries []*pluginv1.ConfigEntry) error {
			s.Configure(entries)
			return nil
		}),
		sdkruntime.WithConfigurationChecks(s.Checks()),
	)
}

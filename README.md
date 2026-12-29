# Chaptarr for Silo

A page in Silo to find and add audiobooks and ebooks with Chaptarr, and
an Autoscan source that scans books into Silo when Chaptarr imports them.
The page is in English, or in Swedish when the browser prefers it.

Unofficial: not affiliated with Silo or Chaptarr.

## Install

1. In Silo, open Admin > Plugins and add this repository, then install
   **Chaptarr** from the catalog. Silo then also finds new versions:

   ```
   https://raw.githubusercontent.com/izzseezzs/book-silo-plugin/main/index.json
   ```

   Or download the file for your server from
   [Releases](https://github.com/izzseezzs/book-silo-plugin/releases) (`amd64`
   for Intel and AMD, `arm64` for ARM) and upload it there. Uploaded copies get
   no updates.
2. In the plugin's settings, enter the Chaptarr URL and API key (Chaptarr:
   Settings > General), then use Check Connection.
3. Open **Books** in the sidebar.
4. For automatic scans, add a **Chaptarr** source under Autoscan. No path
   rewrites are needed when both containers see the books at the same path.

## Who can use it

Admins, and accounts that can see the library named in the plugin settings
under "Library that gives access". The default is `Audiobooks`; enter your
library's name if it is called something else. To keep the page to admins,
enter a name that no library has. Silo shows the menu link to every account; others get
a "no access" page and every request is refused. The check follows the account
and its access group, not a profile's own library limits. A change in Silo
takes up to 30 seconds. If Silo cannot answer, access is refused.

## Limits

- Each account can add 10 books in a calendar month (UTC). Change this in the
  plugin settings; 0 means no limit. Cancelled and failed requests don't count.
- Each account can do 5 searches in a minute, and 10 adds or "Search now".
- Admins have no limits.

## Who added what

**My books** shows what an account added, and marks books that have arrived.
For admins it is called **Requests** and shows everyone's, with account names.
The plugin keeps this in its own encrypted storage in Silo and shows the last
12 months. Books added before version 0.5.0, or in Chaptarr itself, have no
name.

A user can cancel their own request, and an admin any request, until the book
is downloaded. Chaptarr then stops looking for the book and stops its download,
unless that download also holds other books. The book stays in Chaptarr,
unmonitored.

## How it works

- New books go to Chaptarr's default root folder for the format, with that
  folder's quality and metadata profiles.
- Only the chosen book is monitored, not the author's other books. Authors
  already in Chaptarr keep their settings.
- Adding a book starts a search for it right away.
- The first Autoscan poll starts from now. Later polls report the folder of
  each imported, converted, renamed or deleted book.
- Covers in search results load from the book site, which sees the visitor's IP
  address. Covers of books in Chaptarr load through Silo.

## Development

`./build.sh [version]` tests and builds in the Go image. `tools/devserver`
serves the page without Silo. It lets every visitor in, so keep it on 127.0.0.1.

To release, set the version in `manifest.json`, `main.go` and `build.sh`, then
push a tag such as `v1.2.3`. GitHub builds and publishes it, and
updates `index.json`.

## License

MIT, see [LICENSE](LICENSE).

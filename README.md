# Harbor

A free media server for Windows, for people who want their photos, videos and movies on their own PC without Docker or network setup. It works alongside Google Photos: keep Google's small copies as a safety net, and the originals at home.

This repository holds the Windows app and its server. The iPhone app is in [harborapp](https://github.com/jamesruntas/harborapp).

## What it does

- **Photos and videos:** finds and dates everything in one folder, and shows it by year and month.
- **Favorites and albums:** the same ones on the PC and the iPhone. Deleting an album keeps its photos.
- **iPhone:** pairs with a QR code. The app uploads new photos over home Wi-Fi, browses the library, saves originals back to the phone and deletes.
- **Google Takeout import:** give it the folder of ZIPs. It restores the dates, skips photos you already have and shows a preview before copying anything.
- **Movies and TV:** sorts a second folder into shows, seasons, extras and movies, and plays them on the iPhone, MKV and AVI included.
- **Backup:** copies the photo folder to another drive with one click. It never removes files from the backup.

Deleted photos go to the Windows Recycle Bin.

## How it fits together

`harbor.exe` is the window (Go, Wails and React). It starts `server\server.exe` (Go), which does the work and answers on port 4242. The iPhone uses the same server over home Wi-Fi, or through [Tailscale](https://tailscale.com) when away. Every request from another device needs the access token from Settings.

The API is described in [API.md](API.md).

Everything Harbor stores itself (database, settings, thumbnails and `server.log`) is in `%APPDATA%\Harbor`, never in this folder. Your paths and token are in `settings.json` there.

## Away from home

Install Tailscale on the PC and the iPhone, with the same account. It connects the two directly and encrypts everything, so the router needs no changes and nothing is open to the internet. Harbor finds the PC's Tailscale address itself.

The PC must be on, awake and running Harbor. New photos are still uploaded only on home Wi-Fi.

## Build and run

You need:

- Go 1.26.1 for the server. The window needs Go 1.23, because Wails 2 breaks on 1.25 and later. That is why there are two `go.mod` files.
- Wails 2.11 and Node 22
- TDM-GCC on `PATH`, for SQLite
- A folder with `exiftool.exe` and a recent `ffmpeg.exe`

```powershell
$env:HARBOR_TOOLS = "C:\path\to\tools"   # the folder with exiftool and ffmpeg

cd server
go test ./...
go build -o server.exe .

cd ..
wails dev      # or: wails build, then build\bin\harbor.exe
```

Build the server first: the window starts `server\server.exe` from this folder. Close Harbor before rebuilding, because Windows locks the running file.

To start everything with one click, make a shortcut to `build\bin\harbor.exe` and add these to `settings.json` while Harbor is closed:

```json
"tools_dir": "C:\\path\\to\\tools",
"iphone_app_dir": "C:\\path\\to\\harborapp"
```

With `iphone_app_dir`, Harbor also runs Expo and shows a code in Settings that opens the app on the iPhone. Closing Harbor stops it all.

## Good to know when changing the code

- **HEIC:** iPhone photos are made of tiles. FFmpeg needs `[0:g:0]` to get the whole picture; `[0:v:0]` gives one corner. The Windows viewer can't show HEIC, so it uses `/api/preview`.
- **Backup:** Robocopy runs with `/E`, never `/MIR`, which would delete from the backup. Exit codes 0 to 7 mean success.
- **Video times:** cameras store them in UTC, unlike photos. Harbor turns them into the local time (`server\videodates.go`).
- **Empty files** are left on disk but hidden until they have content.
- **`server\cgo_windows.go`** strips the debug data that makes Windows refuse to run the server.
- **`frontend\wailsjs`** is edited by hand when a method is added to `app.go`.
- **Movies and TV** are sorted by name alone (`server\movienames.go`): `Show/Season 1/Show S01E02 Title.mkv`, `Movie (1999)/Movie.mkv`, and an `Extras` folder in either. Pictures named `cover` or `poster` next to them become covers.
- **Playing on iPhone** (`server\playback.go`): MKVs with H.264 or HEVC are copied into an MP4 without losing quality. Other formats are converted while they play, on the graphics card if possible. Results are kept in `%APPDATA%\Harbor\playback`, up to 20 GB; the originals are never changed. To test with FFmpeg, set `HARBOR_TEST_FFMPEG` to `ffmpeg.exe`.
- **Library videos on iPhone** (`server\lightvideos.go`): the phone plays light copies, kept in `%APPDATA%\Harbor\light-videos`. Harbor makes them in the background, newest first, on the graphics card. Expect roughly 1 GB per hour of video. Deleting the folder is safe; it fills again.
- **Takeout** unpacks the whole export in `%TEMP%` first, so it needs that much free space.

## Not done yet

- A finished installer (`harbor.iss` is a start)
- Search
- Shows and seasons in the Windows window, which still lists movie files
- iCloud import

## License

[MIT](LICENSE)

One library the server uses, [go-exiftool](https://github.com/barasher/go-exiftool), is under GPL-3.0. Harbor's own code stays MIT, but if you share a built `server.exe`, the GPL applies to that program as a whole: offer its source along with it.

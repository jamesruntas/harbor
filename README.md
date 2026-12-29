# Harbor

A free media server for Windows, for people who want their photos, videos and movies on their own PC without Docker or network setup. It works alongside Google Photos: keep Google's small copies as a safety net, and the originals at home.

This repository holds the Windows app and its server. The iPhone app is in [harborapp](https://github.com/jamesruntas/harborapp).

## What it does

- **Photos and videos:** finds and dates everything in one folder, and shows it by year and month.
- **iPhone:** pairs with a QR code. The app uploads new photos over home Wi-Fi, browses the library, saves originals back to the phone and deletes.
- **Google Takeout import:** give it the folder of ZIPs. It restores the dates, skips photos you already have and shows a preview before copying anything.
- **Movies and TV:** streams from a second folder.
- **Backup:** copies the photo folder to another drive with one click. It never removes files from the backup.

Deleted photos go to the Windows Recycle Bin.

## How it fits together

`harbor.exe` is the window (Go, Wails and React). It starts `server\server.exe` (Go), which does the work and answers on port 4242. The iPhone uses the same server over home Wi-Fi, or through Tailscale when away. Every request from another device needs the access token from Settings.

The API is described in [API.md](API.md).

Everything Harbor stores itself (database, settings, thumbnails and `server.log`) is in `%APPDATA%\Harbor`, never in this folder. Your paths and token are in `settings.json` there.

## Build and run

You need:

- Go 1.26.1 for the server. The window needs Go 1.23, because Wails 2 breaks on 1.25 and later. That is why there are two `go.mod` files.
- Wails 2.11 and Node 22
- TDM-GCC on `PATH`, for SQLite
- A folder with `exiftool.exe` and a recent `ffmpeg.exe`

```powershell
$env:HARBOR_TOOLS = "C:\path\to\tools"   # the folder with exiftool and ffmpeg
$env:HARBOR_NO_TSNET = "1"               # leave Tailscale off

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
"iphone_app_dir": "C:\\path\\to\\harborapp",
"no_tailscale": true
```

With `iphone_app_dir`, Harbor also runs Expo and shows a code in Settings that opens the app on the iPhone. Closing Harbor stops it all.

## Good to know when changing the code

- **HEIC:** iPhone photos are made of tiles. FFmpeg needs `[0:g:0]` to get the whole picture; `[0:v:0]` gives one corner. The Windows viewer can't show HEIC, so it uses `/api/preview`.
- **Backup:** Robocopy runs with `/E`, never `/MIR`, which would delete from the backup. Exit codes 0 to 7 mean success.
- **Empty files** are left on disk but hidden until they have content.
- **`server\cgo_windows.go`** strips the debug data that makes Windows refuse to run the server.
- **`frontend\wailsjs`** is edited by hand when a method is added to `app.go`.
- **Takeout** unpacks the whole export in `%TEMP%` first, so it needs that much free space.

## Not done yet

- A finished installer (`harbor.iss` is a start)
- Search, and views for albums and favourites
- Movie details and posters, and reliable thumbnails for MKV
- iCloud import

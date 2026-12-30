# Harbor

A free media server for Windows, for people who want their photos, videos and movies on their own PC without Docker or network setup. It works alongside Google Photos: keep Google's small copies as a safety net, and the originals at home.

This repository holds the Windows app and its server. The iPhone app is in [harborapp](https://github.com/jamesruntas/harborapp).

![The Harbor window: a photo library by month, with favorites and albums](portfolio/media/window-photos.jpg)

<p>
  <img src="portfolio/media/phone-years.jpg" width="19%" alt="iPhone: whole years of photos in one grid">
  <img src="portfolio/media/phone-video.jpg" width="19%" alt="iPhone: a video playing">
  <img src="portfolio/media/phone-albums.jpg" width="19%" alt="iPhone: favorites and albums">
  <img src="portfolio/media/phone-movies.jpg" width="19%" alt="iPhone: movies and TV shows">
  <img src="portfolio/media/phone-show.jpg" width="19%" alt="iPhone: a show with its seasons">
</p>

The pictures and titles are generated, and the iPhone app is shown in a phone-sized browser view.

## What it does

- **Photos and videos:** finds and dates everything in one folder, and shows it by year and month.
- **Favorites and albums:** the same ones on the PC and the iPhone. Deleting an album keeps its photos.
- **iPhone:** pairs with a QR code. The app uploads new photos over home Wi-Fi, browses the library, saves originals back to the phone and deletes.
- **Google Takeout import:** give it the folder of ZIPs. It restores the dates, skips photos you already have and shows a preview before copying anything.
- **Movies and TV:** sorts a second folder into shows, seasons, extras and movies, and plays them on the iPhone, MKV and AVI included.
- **Backup:** copies the photo folder to another drive with one click. It never removes files from the backup.

Deleted photos go to the Windows Recycle Bin.

## How it fits together

```mermaid
flowchart LR
  phone[iPhone<br>Harbor app in Expo Go]
  subgraph pc[Windows PC]
    window[harbor.exe<br>window]
    server[server.exe<br>does the work]
    metro[Expo<br>sends the app's code]
    photos[(Photos folder)]
    movies[(Movies and TV folder)]
    data[(Database, thumbnails,<br>light copies)]
    tools[FFmpeg and ExifTool]
  end
  takeout[Google Takeout ZIPs]
  backup[(Second drive)]
  phone <-->|home Wi-Fi or Tailscale| server
  metro -->|home Wi-Fi or Tailscale| phone
  window -->|starts, asks| server
  window -->|starts| metro
  server <--> photos
  movies --> server
  server <--> data
  server --> tools
  takeout -->|import| photos
  photos -->|copies, never deletes| backup
```

`harbor.exe` is the window (Go, Wails and React). It starts `server\server.exe` (Go), which does the work and answers on port 4242. The iPhone uses the same server over home Wi-Fi, or through [Tailscale](https://tailscale.com) when away. Every request from another device needs the access token from Settings. So does any website open on the PC itself: only Harbor's own window gets in without it.

The API is described in [API.md](API.md).

Everything Harbor stores itself (database, settings, thumbnails and `server.log`) is in `%APPDATA%\Harbor`, never in this folder. Your paths and token are in `settings.json` there. If that file has a mistake, Harbor says so and doesn't start, rather than replacing it.

## Away from home

Install Tailscale on the PC and the iPhone, with the same account. It connects the two directly and encrypts everything, so the router needs no changes and nothing is open to the internet. Harbor finds the PC's Tailscale address itself.

The PC must be on, awake and running Harbor. New photos are still uploaded only on home Wi-Fi.

## Decisions that shaped it

- **Dropping GPTH:** the first Takeout import used Google Photos Takeout Helper. In a test, the version I shipped lost most dates and dropped photos that were only in albums. Harbor now reads Google's export itself and compares photos by content, not by name.
- **HEIC tiles:** thumbnails of iPhone photos showed one enlarged corner, because HEIC stores a photo as a grid of tiles and FFmpeg picked the first. Harbor asks for the assembled picture instead.
- **Tailscale as an app, not built in:** the built-in version reached the server, but not Expo, which the phone loads the app from. The Tailscale app covers both, and `server.exe` went from 26.1 to 9.4 MB.
- **Light copies of videos:** most of my videos needed more than 10 Mbit/s and had their index at the end of the file, so they started slowly on the phone. Harbor makes a copy of about 3 Mbit/s with the index in front. One 78 MB video became 14 MB.
- **Converting movies only as needed:** iPhones play neither MKV nor AVI. Harbor looks inside each file when it is opened, repackages it without losing quality if it can, and converts the rest while it plays.

## Build and run

There is no installer yet, so you build Harbor yourself on Windows 10 or 11.

**1. Install the programs**

- [Go](https://go.dev/dl/), any version from 1.21. It downloads the exact versions that Harbor needs.
- [Node.js](https://nodejs.org/en/download) 22 or newer
- [TDM-GCC](https://jmeubank.github.io/tdm-gcc/), the C compiler for the database. Let its installer add it to `PATH`.
- Wails 2.11, in PowerShell: `go install github.com/wailsapp/wails/v2/cmd/wails@v2.11.0`

**2. Make a tools folder,** such as `C:\Tools`, with these three in it:

- `exiftool.exe`: download the Windows version of [ExifTool](https://exiftool.org), unpack it and rename `exiftool(-k).exe`.
- `exiftool_files`: the folder that comes with it. ExifTool doesn't run without it.
- `ffmpeg.exe`: from the `bin` folder of a recent [FFmpeg build](https://www.gyan.dev/ffmpeg/builds/). The essentials build is enough.

**3. Build,** in a new PowerShell window in this folder. The server comes first, because the window starts `server\server.exe`.

```powershell
cd server
go build -o server.exe .
cd ..

$env:GOTOOLCHAIN = "go1.24.5"   # Wails 2.11 has problems with newer versions
wails build
Remove-Item Env:GOTOOLCHAIN     # the server needs its own, newer version
```

**4. Start** `build\bin\harbor.exe`. In Settings (⚙), choose your Tools Directory and save, then close Harbor and start it again. It remembers the folder. A red bar tells you if a tool is missing.

Photos go into `Pictures\Harbor`, which Harbor creates. You can choose another folder in Settings. New files in it appear by themselves.

For one-click starting, make a shortcut to `harbor.exe`. Close Harbor before rebuilding, because Windows locks the running files.

**Tests:** `go test ./...` in `server`. Set `HARBOR_TOOLS` to your tools folder first, or the tests that need the tools are skipped.

### Starting the iPhone app too

Close Harbor and add the folder of [harborapp](https://github.com/jamesruntas/harborapp) to `%APPDATA%\Harbor\settings.json`:

```json
"iphone_app_dir": "C:\\path\\to\\harborapp"
```

With `iphone_app_dir`, Harbor also runs Expo and shows a code in Settings that opens the app on the iPhone. Closing Harbor stops it all.

## Good to know when changing the code

- **HEIC:** iPhone photos are made of tiles. FFmpeg needs `[0:g:0]` to get the whole picture; `[0:v:0]` gives one corner. The Windows viewer can't show HEIC, so it uses `/api/preview`.
- **Backup:** Robocopy runs with `/E`, never `/MIR`, which would delete from the backup, and with `/MIN:1`, so a photo that became empty never replaces its good copy. The window says "2 copies" only when this photo folder was backed up to this destination and nothing new came since. Exit codes 0 to 7 mean success.
- **Video times:** cameras store them in UTC, unlike photos. Harbor turns them into the local time (`server\videodates.go`).
- **Empty files** are left on disk but hidden until they have content. Files that are gone are hidden too, and keep their albums in case they come back. A photo moved within the library is recognized by its name and time.
- **Dates:** what the photo says comes first, then Google's date, then one in the file name (`dateFromName`).
- **Numbers of photos** begin at the current time in a new library, because pictures are cached by number in three places.
- **`server\cgo_windows.go`** strips the debug data that makes Windows refuse to run the server.
- **`frontend\wailsjs`** is edited by hand when a method is added to `app.go`.
- **Movies and TV** are sorted by name alone (`server\movienames.go`): `Show/Season 1/Show S01E02 Title.mkv`, `Movie (1999)/Movie.mkv`, and an `Extras` folder in either. Pictures named `cover` or `poster` next to them become covers.
- **Playing on iPhone** (`server\playback.go`): MKVs with H.264 or HEVC are copied into an MP4 without losing quality. Other formats are converted while they play, on the graphics card if possible. Results are kept in `%APPDATA%\Harbor\playback`, up to 20 GB; the originals are never changed. To test with FFmpeg, set `HARBOR_TEST_FFMPEG` to `ffmpeg.exe`.
- **Library videos on iPhone** (`server\lightvideos.go`): the phone plays light copies, kept in `%APPDATA%\Harbor\light-videos`. Harbor makes them in the background, newest first, on the graphics card. Expect roughly 1 GB per hour of video. Deleting the folder is safe; it fills again.
- **Takeout** unpacks the whole export in `%TEMP%` first, so it needs that much free space. Each photo's details are saved right after it is copied. Folder names in other languages were tested with made-up exports only.

## Not done yet

- A finished installer (`harbor.iss` is a start)
- Search
- Shows and seasons in the Windows window, which still lists movie files
- iCloud import

## License

[MIT](LICENSE)

One library the server uses, [go-exiftool](https://github.com/barasher/go-exiftool), is under GPL-3.0. Harbor's own code stays MIT, but if you share a built `server.exe`, the GPL applies to that program as a whole: offer its source along with it.

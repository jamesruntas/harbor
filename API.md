# Harbor Server API

Base URL (LAN): `http://<pc-ip>:4242`
Base URL (remote): `http://<pc-tailscale-ip>:4242` *(through the PC's Tailscale app)*

All requests except those from Harbor's own window require:
```
Authorization: Bearer <api_token>
```
The token is in `%AppData%\Harbor\settings.json` → `api_token`. Display it in Settings → Copy.

---

## Authentication

| Scenario | How |
|---|---|
| Harbor's window and `harbor.exe` | Loopback (`127.0.0.1`), no token required |
| Websites and other pages open on the same PC | Refused without the token. The server checks `Host`, `Origin`, `Referer` and `Sec-Fetch-Site`, because any website can send requests to this PC. |
| iOS app (LAN) | `Authorization: Bearer <token>` header, including image and video requests — a token in the URL is not accepted |
| iOS app (remote) | `Authorization: Bearer <token>` header over Tailscale |
| Browser on another device | ❌ Always `401 Unauthorized` — browsers cannot set `Authorization` headers on plain URL navigation. This is expected. The server has no web UI for external clients; that is the iOS app's job. |

---

## Photo Library

### `GET /api/media`

Paginated media list, newest first.

**Query params**

| Param | Type | Default | Description |
|---|---|---|---|
| `year` | int | `0` | Filter by year. `0` = no filter |
| `month` | int | `0` | Filter by month (1–12). `0` = no filter |
| `favorite` | int | `0` | `1` = only favorites |
| `album` | int | `0` | Only the items in this album. `0` = no filter |
| `undated` | int | `0` | `1` = only items without a believable date |
| `offset` | int | `0` | Pagination offset |

Page size is fixed at 100.

**Response**
```json
{
  "total": 3842,
  "items": [
    {
      "id": 1,
      "filename": "IMG_0042.HEIC",
      "date_taken": "2024:03:15 14:22:01",
      "latitude": 37.7749,
      "longitude": -122.4194,
      "make": "Apple",
      "model": "iPhone 15"
    }
  ]
}
```

`latitude` and `longitude` are omitted when 0. `make`, `model` are omitted when empty.
Videos also have `duration` in seconds, and favorites have `"favorite": true`. Both are omitted otherwise.
`date_taken` format: `"YYYY:MM:DD HH:MM:SS"` (ExifTool convention), in the local time where it was taken.

---

### `GET /api/months`

All year/month buckets that have media, newest first. Used to build a date sidebar. Items without a believable date are in none of them; `GET /api/counts` returns `{"total": 3842, "undated": 12}`.

**Response**
```json
[
  { "year": 2024, "month": 11, "count": 142 },
  { "year": 2024, "month": 10, "count": 89 }
]
```

---

### `GET /api/timeline`

Every photo and video in one compact list, newest first, for a grid that scrolls through the whole library. Items without a believable date come last, with an empty date.

**Query params:** `have` — the `version` of the list the client already has (optional)

**Response**
```json
{
  "version": "7f38d802ea61387",
  "items": [[28050, "2026:12:28 18:20:46", 1, 39, 0]]
}
```

Each item is `[id, date_taken, kind, seconds, favorite]`. Kind is `0` for a photo, `1` for a video and `2` for a GIF. Seconds is the length of a video, or `0` if unknown or not a video. Favorite is `0` or `1`. If nothing changed since `have`, the answer is `{"version": "...", "unchanged": true}`.

---

### `GET /api/media/{id}`

One item, with the size of the original in bytes and `taken`, its time in milliseconds since 1970.

---

### `POST /api/media/delete`

Moves files to the Windows Recycle Bin and removes them from the library.

**Body:** `{"ids": [28050, 28049]}`

**Response:** `{"deleted": [28050], "failed": [{"id": 28049, "error": "..."}]}`

`503` while a Google Takeout import is running.

---

### `POST /api/media/favorite`

Marks items as favorites, or takes the mark away.

**Body:** `{"ids": [28050, 28049], "favorite": true}`

---

### `GET /api/albums`

Every album by name, with the ids of its items, newest first.

**Response:** `{"albums": [{"id": 1, "name": "Summer", "items": [28050, 28049]}]}`

---

### `POST /api/albums`

Makes an album. `items` is optional.

**Body:** `{"name": "Summer", "items": [28050]}`

**Response:** `{"id": 1}`

`400` for an empty name or one over 100 characters, `409` if the name is taken.

---

### `POST /api/albums/{id}`

Changes an album. Every field is optional.

**Body:** `{"name": "Summer 2026", "add": [28051], "remove": [28049]}`

`404` if the album is gone, otherwise the same errors as above.

---

### `DELETE /api/albums/{id}`

Deletes the album. Its photos stay in the library.

---

### `GET /api/thumbnail/{id}`

200px wide JPEG thumbnail, original aspect ratio. With `?size=large` the short edge is 512px, for a grid with few columns on a sharp screen. Generated on first request if it doesn't exist yet. `Cache-Control: immutable` — safe to cache indefinitely by ID.

**Path param:** `id` — media item ID from `/api/media`

---

### `GET /api/preview/{id}`

JPEG for full-screen viewing, up to 2048px on the long edge, rotated upright. Generated on first request, then cached on disk. Use this rather than `/api/stream` to show photos: it is much smaller, and browsers cannot display HEIC originals.

**Path param:** `id` — media item ID from `/api/media`

---

### `GET /api/stream/{id}`

Original file (HEIC, JPG, PNG, MP4, MOV). Supports HTTP range requests — required for video seeking.

**Path param:** `id` — media item ID from `/api/media`

Content-Type is inferred from the file extension.

To watch a video on the phone, ask `/api/media/{id}/play` for an address instead: originals are heavy and start slowly.

---

### `POST /api/media/{id}/play`

Returns the address to watch a library video from.

```json
{"url": "/api/media/42/light"}
```

This is a copy made for watching: MP4, at most 1080 lines and about 3 Mbit/s, with its index in front. If there is no copy yet, Harbor makes it and answers after 8 seconds at most. When the copy takes longer, or the PC has no suitable graphics card, the address is that of the original (`/api/stream/{id}`). Both need the token. `404` if the video or its file is gone.

---

### `GET /api/media/{id}/light`

The copy itself. Supports HTTP range requests. `404` if there is none.

---

## iPhone Upload

The phone asks which photos are missing, then sends them one by one. Both requests answer `503` while a Google Takeout import is under way, `503` if `media_folder` can't be opened, and `500` if it is not set. The message can be shown to the user.

### `POST /api/upload/check`

**Request**
```json
{ "items": [{ "name": "IMG_0099.HEIC", "taken": 1766255415000 }] }
```

`taken` is the capture time in milliseconds since 1970. Send at most a few thousand items at once.

**Response** — one answer per item, in the same order
```json
{ "results": ["send"] }
```

| Answer | Meaning |
|---|---|
| `have` | The library has a file with this name and capture time (to the second), and it is not empty |
| `send` | Upload it |
| `skip` | Harbor does not store it: unsupported type, or Snapchat chat media (`cm-chat-media-*`) |

### `POST /api/upload/have`

Whether the library has a file with exactly this content, so it need not be sent.

**Request**
```json
{ "size": 2481033, "md5": "5d41402abc4b2a76b9719d911017c592" }
```

**Response**
```json
{ "have": true }
```

---

### `POST /api/upload`

Upload one photo or video. The request body is the file itself, of any size.

| Header | Value |
|---|---|
| `X-Harbor-Filename` | File name, percent-encoded |
| `X-Harbor-Taken` | Capture time in milliseconds since 1970 |

The file is saved as `media_folder/2025-06/2025-06-15T120000_IMG_0099.HEIC`, with the capture time as its file time, and indexed immediately. Contents already in the library are not stored again. A 0-byte library file with the same name and capture time is filled in. No other file is ever replaced.

**Response**
```json
{ "status": "added", "filename": "2025-06-15T120000_IMG_0099.HEIC" }
```

`status` is `added`, `filled` (an empty file) or `duplicate`.

**Errors**

| Status | Meaning |
|---|---|
| `400` | A header is missing or invalid |
| `415` | Harbor does not store this kind of file |
| `422` | The file is empty |
| `500` | Disk write error |

---

## Movies & TV

### `GET /api/movies/library`

Every show and movie, sorted by title. Harbor works out what a file is from its folder and file names.

**Response**
```json
{
  "folder_set": true,
  "titles": [
    {
      "key": "harbor-lights",
      "kind": "show",
      "title": "Harbor Lights",
      "poster": "1x9k2",
      "backdrop": "7dq03",
      "still": 12,
      "seasons": [
        { "number": 1, "cover": "4bb8z", "episodes": [{ "id": 12, "number": 1, "title": "The Buoy", "seconds": 1740.3 }] }
      ],
      "extras": [{ "id": 40, "group": "Interviews", "title": "The Crew", "seconds": 301 }]
    },
    { "key": "movie-the-long-pier-1999", "kind": "movie", "title": "The Long Pier", "year": 1999, "still": 50, "movie": { "id": 50, "title": "The Long Pier", "seconds": 6120 } }
  ]
}
```

- Season `0` holds the specials. An episode has `last` when its file holds several, and `broken: true` when the file is unfinished or damaged.
- `poster` (upright), `backdrop` (wide) and `cover` are versions of a picture, for caching. They are left out if there is none; then use the thumbnail of the video in `still`.

---

### `GET /api/movies/cover/{key}`

A picture from the movies folder. **Query params:** `kind` (`poster` or `backdrop`), or `season` for the cover of a season.

---

### `POST /api/movies/{id}/play`

Gets a video ready for iPhone and returns the address to play it from.

| Status | Meaning |
|---|---|
| `200` | `{"url": "/play/<key>/index.m3u8"}` or `{"url": "/play/<key>/video.mp4"}` |
| `202` | Still getting ready: ask again |
| `422` | It can't be played. The text says why |

Addresses under `/play/` need no token, because players don't send it with every request. The random key gives access to that one video, and stops working 12 hours after it was last used or when Harbor closes.

---

### `POST /api/movies/index`

Looks for new, changed and removed files in the movies folder. `GET /api/movies/index/status` returns the progress.

---

### `GET /api/movies`

Paginated movie list, sorted alphabetically.

**Query params:** `offset` (int, default 0). Page size 100.

**Response**
```json
{
  "total": 58,
  "items": [
    {
      "id": 3,
      "filename": "Interstellar.mkv",
      "size": 8589934592,
      "modified_at": "2024-01-10T12:00:00Z"
    }
  ]
}
```

---

### `GET /api/movies/thumbnail/{id}`

480px JPEG of a scene about a fifth into the video. `404` for a damaged file.

---

### `GET /api/movies/stream/{id}`

Original movie file with range-request support. iPhones only play some of these; use `play` instead.

---

## Real-time Events

### `GET /api/events`

Server-Sent Events stream. Connect once and keep open.

**Events**

| Event | When |
|---|---|
| `new-file` | A new file arrived in `media_folder` (watcher or upload) |
| `index-done` | Background photo index job completed |
| `movies-done` | Background movie index job completed |
| `backup-done` | Robocopy backup job completed |
| `deleted` | Photos or videos were deleted, or their files are gone |
| `albums` | Albums or favorites changed |
| `problems` | What `GET /api/problems` returns may have changed |

**Usage (Swift)**
```swift
let url = URL(string: "http://\(host)/api/events")!
var request = URLRequest(url: url)
request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
let (bytes, _) = try await URLSession.shared.bytes(for: request)
for try await line in bytes.lines {
    if line.hasPrefix("data:") { /* handle event */ }
}
```

---

## Settings

### `GET /api/settings`

**Response**
```json
{
  "media_folder": "C:\\Photos",
  "movies_folder": "D:\\Movies",
  "backup_dest": "E:\\Backup",
  "tools_dir": "",
  "api_token": "0e21fab4..."
}
```

The iOS app only needs `api_token` from this — retrieved once during QR pairing and stored in Keychain.

---

## Pairing

### `GET /api/pairing`

The PC's address on the home network, its Tailscale address and the token. The pairing QR code in Settings holds the same. `tailscale_url` is empty if the PC is not connected to Tailscale.

**Response**
```json
{
  "lan_url": "http://192.168.1.50:4242",
  "tailscale_url": "http://100.x.y.z:4242",
  "token": "0e21fab4..."
}
```

The iPhone scans the code once and keeps it in the Keychain. It tries the home network first and, if that is not quick, Tailscale too. It checks again every 30 seconds, and asks for the addresses again every 10 minutes in case they changed.

---

## Not Exposed to iOS

These endpoints are Wails desktop UI only and not needed by the iOS app:

- `POST /api/index` — looks for new files in `media_folder`
- `GET /api/index/status` — progress, and in `left` what was left out: `empty`, `unsupported` by extension, `folders` that can't be opened, `failed`
- `GET /api/problems` — `{"problems": ["..."]}`, what keeps Harbor from working fully, such as a missing tool
- `GET /api/media/{id}/state` and `GET /api/movies/state/{id}` — why a video doesn't play: `{"state": "ok"}` (the format), `damaged` or `missing`
- `POST /api/takeout/start` / `status` / `confirm` / `cancel` — Google Takeout import. `unfinished` in the status is the folder of an import that was cut short; `DELETE /api/takeout/unfinished` forgets it.
- `GET /api/backup/drives` / `status` / `POST /api/backup/start` — backup management
- `POST /api/settings` — settings write. Changed folders must exist; the error says what is wrong.

import { Fragment, useState, useEffect, useRef, useCallback } from 'react'
import { QRCodeSVG } from 'qrcode.react'
import {
  CallServer, GetStartProblem, GetMonths, GetSettings,
  GetIndexStatus, PickFolder,
  GetMovies, GetMoviesStatus,
  GetTakeoutStatus, ConfirmTakeout, CancelTakeout,
  GetBackupDrives, GetBackupStatus, GetPairing, GetPhoneApp,
} from '../wailsjs/go/main/App'

const MONTH_NAMES = [
  '', 'January', 'February', 'March', 'April', 'May', 'June',
  'July', 'August', 'September', 'October', 'November', 'December',
]

function formatDate(raw) {
  if (!raw) return '—'
  const normalized = raw.replace(/^(\d{4}):(\d{2}):(\d{2})/, '$1-$2-$3')
  const d = new Date(normalized)
  if (isNaN(d)) return raw
  return d.toLocaleDateString('en-GB', { day: 'numeric', month: 'short', year: 'numeric' })
}

function formatSize(bytes) {
  if (bytes >= 1e9) return (bytes / 1e9).toFixed(1) + ' GB'
  if (bytes >= 1e6) return (bytes / 1e6).toFixed(0) + ' MB'
  return (bytes / 1e3).toFixed(0) + ' KB'
}

function formatTimeAgo(isoStr) {
  if (!isoStr) return 'never'
  const diff = Date.now() - new Date(isoStr).getTime()
  const mins = Math.floor(diff / 60000)
  if (mins < 2) return 'just now'
  if (mins < 60) return `${mins}m ago`
  const hrs = Math.floor(mins / 60)
  if (hrs < 24) return `${hrs}h ago`
  return `${Math.floor(hrs / 24)}d ago`
}

function stripExt(filename) {
  return filename.replace(/\.[^.]+$/, '')
}

function isVideo(filename) {
  return /\.(mp4|mov|m4v|3gp|webm|mkv|avi|mpe?g|mts|wmv)$/i.test(filename)
}

// These can be animated, so the viewer shows the original instead of a JPEG.
function isAnimated(filename) {
  return /\.(gif|webp)$/i.test(filename)
}

// 0:07, 12:34 or 1:02:03
function formatLength(seconds) {
  const s = Math.max(1, Math.round(seconds)) // as on the iPhone
  const minutes = Math.floor(s / 60)
  const two = n => String(n).padStart(2, '0')
  return minutes < 60 ? `${minutes}:${two(s % 60)}` : `${Math.floor(minutes / 60)}:${two(minutes % 60)}:${two(s % 60)}`
}

// One request to the server. Throws what went wrong as an Error.
async function call(method, path, body) {
  const answer = JSON.parse(await CallServer(method, path, body ? JSON.stringify(body) : ''))
  if (answer?.error) throw new Error(answer.error)
  return answer
}

const PAGE_SIZE = 100 // fixed by the server

// What the library shows: everything, a year or month, the favorites, or one album.
const EVERYTHING = { year: 0, month: 0, favorite: false, album: 0, undated: false }

const mediaPage = ({ year, month, favorite, album, undated }, offset) =>
  call('GET', `/api/media?year=${year}&month=${month}&offset=${offset}${favorite ? '&favorite=1' : ''}${album ? `&album=${album}` : ''}${undated ? '&undated=1' : ''}`)

// Thumbnails are cached forever by URL. Bump the version when the server changes
// how they are made (v2: whole HEIC picture instead of one tile).
const thumbnailUrl = id => `http://127.0.0.1:4242/api/thumbnail/${id}?v=2`
const previewUrl   = id => `http://127.0.0.1:4242/api/preview/${id}`

// ── Albums ────────────────────────────────────────────────────────────────────

// A text field for an album's name. Enter saves, Escape cancels.
function NameInput({ initial = '', onSave, onCancel }) {
  const [name, setName] = useState(initial)
  const [error, setError] = useState(null)

  async function onKeyDown(e) {
    e.stopPropagation() // the viewer listens to keys too
    if (e.key === 'Escape') onCancel()
    if (e.key !== 'Enter' || !name.trim()) return
    try { await onSave(name.trim()) } catch (err) { setError(err.message) }
  }

  return (
    <div className="name-input">
      <input autoFocus value={name} maxLength={100} placeholder="Album name" aria-label="Album name"
        onChange={e => { setName(e.target.value); setError(null) }} onKeyDown={onKeyDown} />
      {error && <p className="name-error">{error}</p>}
    </div>
  )
}

// The name of the open album, with what can be done to it.
function AlbumBar({ album, onChanged, onDeleted }) {
  const [mode, setMode] = useState(null) // 'rename' or 'delete'
  const [error, setError] = useState(null)

  async function rename(name) {
    await call('POST', `/api/albums/${album.id}`, { name })
    setMode(null)
    onChanged()
  }
  async function remove() {
    try {
      await call('DELETE', `/api/albums/${album.id}`)
      onDeleted()
    } catch (e) { setError(e.message) }
  }

  if (mode === 'rename') {
    return <div className="album-bar"><NameInput initial={album.name} onSave={rename} onCancel={() => setMode(null)} /></div>
  }
  return (
    <div className="album-bar">
      <h2>{album.name}</h2>
      {mode === 'delete' ? (
        <>
          <span className="album-question">Delete this album? Its photos stay in Harbor.</span>
          <button className="index-btn" onClick={remove}>Delete Album</button>
          <button className="index-btn secondary" onClick={() => setMode(null)}>Cancel</button>
        </>
      ) : (
        <>
          <button className="index-btn secondary" onClick={() => setMode('rename')}>Rename</button>
          <button className="index-btn secondary" onClick={() => setMode('delete')}>Delete</button>
        </>
      )}
      {error && <span className="name-error">{error}</span>}
    </div>
  )
}

// In the viewer: a heart, and a list of albums to put the photo in or take it out of.
function ViewerActions({ item, albums, onFavorite, onAlbumsChanged }) {
  const [open, setOpen] = useState(false)
  const [naming, setNaming] = useState(false)
  const [error, setError] = useState(null)

  async function run(work) {
    setError(null)
    try { await work() } catch (e) { setError(e.message) }
  }
  const toggleAlbum = (album, isIn) => run(async () => {
    await call('POST', `/api/albums/${album.id}`, { [isIn ? 'remove' : 'add']: [item.id] })
    await onAlbumsChanged()
  })
  async function create(name) {
    await call('POST', '/api/albums', { name, items: [item.id] })
    setNaming(false)
    await onAlbumsChanged()
  }

  return (
    <div className="lb-actions">
      <button className={`lb-action ${item.favorite ? 'on' : ''}`} aria-pressed={!!item.favorite}
        title={item.favorite ? 'Remove from Favorites' : 'Add to Favorites'}
        onClick={() => run(() => onFavorite(item, !item.favorite))}>
        {item.favorite ? '♥' : '♡'}
      </button>
      <button className="lb-action text" aria-expanded={open} onClick={() => setOpen(o => !o)}>Albums</button>
      {error && <span className="name-error">{error}</span>}
      {open && (
        <div className="lb-albums">
          {albums.map(album => {
            const isIn = album.items.includes(item.id)
            return (
              <label key={album.id}>
                <input type="checkbox" checked={isIn} onChange={() => toggleAlbum(album, isIn)} />
                <span>{album.name}</span>
              </label>
            )
          })}
          {naming
            ? <NameInput onSave={create} onCancel={() => setNaming(false)} />
            : <button className="lb-new" onClick={() => setNaming(true)}>+ New Album</button>}
        </div>
      )}
    </div>
  )
}

// ── Lightbox ──────────────────────────────────────────────────────────────────

const UNPLAYABLE = {
  ok: "Harbor can't play this kind of video on the PC yet. The file itself is complete, and other players can open it.",
  damaged: 'This file is incomplete or damaged. It may not have finished downloading or copying. Get it again if you can.',
  missing: 'This file is no longer there. Its drive may be disconnected, or it was moved or deleted.',
  unknown: "Harbor can't play this video.",
}

function Lightbox({ item, items, streamUrl, onClose, onPrev, onNext, actions }) {
  const [failed, setFailed] = useState(null) // video this PC cannot play: { id, state }

  // Finds out whether the file or only its format is the reason.
  async function explain(id) {
    setFailed({ id, state: null })
    let state = 'unknown'
    try {
      state = (await call('GET', forceVideo ? `/api/movies/state/${id}` : `/api/media/${id}/state`)).state
    } catch {}
    setFailed(f => (f?.id === id ? { id, state } : f))
  }

  useEffect(() => {
    function onKey(e) {
      if (e.key === 'Escape') onClose()
      if (e.key === 'ArrowLeft') onPrev()
      if (e.key === 'ArrowRight') onNext()
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [onClose, onPrev, onNext])

  // Match by id: a live refresh replaces the item objects while the viewer is open.
  const idx = items.findIndex(i => i.id === item.id)
  const forceVideo = !('date_taken' in item) // movies always video

  return (
    <div className="lb-overlay" onClick={onClose}>
      <button className="lb-close" onClick={onClose}>✕</button>
      {idx > 0 && (
        <button className="lb-nav lb-prev" onClick={e => { e.stopPropagation(); onPrev() }}>‹</button>
      )}
      {idx < items.length - 1 && (
        <button className="lb-nav lb-next" onClick={e => { e.stopPropagation(); onNext() }}>›</button>
      )}
      <div className="lb-content" onClick={e => e.stopPropagation()}>
        {failed?.id === item.id ? (
          <p className="lb-unplayable">{UNPLAYABLE[failed.state] || 'Checking the file…'}</p>
        ) : (forceVideo || isVideo(item.filename)) ? (
          <video key={item.id} className="lb-media" controls autoPlay src={streamUrl(item.id)} onError={() => explain(item.id)} />
        ) : (
          <img key={item.id} className="lb-media" src={isAnimated(item.filename) ? streamUrl(item.id) : previewUrl(item.id)} alt={item.filename} />
        )}
        <div className="lb-info">
          <span className="lb-name">{item.filename}</span>
          {item.date_taken && <span className="lb-date">{formatDate(item.date_taken)}</span>}
          {item.model && <span className="lb-camera">{item.model}</span>}
          {item.size && <span className="lb-date">{formatSize(item.size)}</span>}
        </div>
        {actions}
      </div>
    </div>
  )
}

// ── iPhone pairing code ───────────────────────────────────────────────────────

function PairingCode() {
  const [pairing, setPairing] = useState(null) // { code, lanUrl, remote } or { error }

  useEffect(() => {
    GetPairing().then(raw => {
      const { lan_url, tailscale_url, token, error } = JSON.parse(raw)
      if (error) throw new Error(error)
      if (!token || !lan_url || lan_url.includes('localhost')) {
        setPairing({ error: 'Connect this PC to your home network, then reopen Settings to get a pairing code.' })
      } else {
        setPairing({ code: raw, lanUrl: lan_url, remote: tailscale_url })
      }
    }).catch(() => setPairing({ error: 'Could not get a pairing code. Restart Harbor and try again.' }))
  }, [])

  if (!pairing) return null
  if (pairing.error) return <p className="setting-hint">{pairing.error}</p>
  return (
    <div className="pairing">
      <QRCodeSVG value={pairing.code} size={168} level="M" marginSize={4} title="iPhone pairing code" />
      <div className="pairing-text">
        <p>In the Harbor app on your iPhone, choose <strong>Scan QR</strong> and point the camera here.</p>
        <p>Both devices need to be on the same Wi-Fi. This PC is at <strong>{pairing.lanUrl}</strong>.</p>
        {pairing.remote
          ? <p>Away from home, the app uses Tailscale at <strong>{pairing.remote}</strong>.</p>
          : <p>To use Harbor away from home, connect this PC to Tailscale, then reopen Settings.</p>}
        <p>The code contains your access token, so don't share a picture of it.</p>
      </div>
    </div>
  )
}

// ── Backup bar ─────────────────────────────────────────────────────────────────

// Says "2 copies" only when the backup in the chosen folder has everything.
function BackupBar({ settings, status, error, onSettings }) {
  if (!settings.backup_dest) return (
    <div className="backup-warning-bar">
      Only 1 copy of your phone media — no backup destination set.{' '}
      <button className="backup-warning-link" onClick={onSettings}>Set up backup</button>
    </div>
  )
  if (!status) return null

  const photos = n => (n === 1 ? '1 photo or video' : `${n.toLocaleString()} photos and videos`)
  const last = status.last_backup_at && `last backed up ${formatTimeAgo(status.last_backup_at)}`
  const failed = error ? `The backup could not start: ${error}`
    : status.status === 'error' && `The backup did not finish: ${status.error}`
  const missing = [
    status.new_files > 0 && `${photos(status.new_files)} not backed up yet`,
    status.other_files > 0 && `${photos(status.other_files)} outside the photo folder ${status.other_files === 1 ? 'is' : 'are'} not part of the backup`,
  ].filter(Boolean)

  let parts
  if (failed) parts = [failed, last]
  else if (!last) parts = ['Harbor has no record of a full backup to this folder yet']
  else if (missing.length) parts = [...missing, last]
  else parts = ['2 copies', last, status.empty_files > 0 && `${status.empty_files === 1 ? '1 empty file' : `${status.empty_files} empty files`} left out`]

  const complete = !failed && last && !missing.length
  return (
    <div className={complete ? 'backup-confidence-bar' : 'backup-warning-bar'}>
      {parts.filter(Boolean).map((part, i) => (
        <Fragment key={part}>{i > 0 && <span className="backup-sep">·</span>}<span>{part}</span></Fragment>
      ))}
    </div>
  )
}

// ── Settings modal ─────────────────────────────────────────────────────────────

// ── Opening the iPhone app ────────────────────────────────────────────────────

// Shown only on a PC that runs the app's code itself, for Expo Go.
function PhoneAppCode({ onShown }) {
  const [app, setApp] = useState(null) // { on, running, url, remote_url, error }
  const [remote, setRemote] = useState(true)

  useEffect(() => {
    let timer
    let closed = false
    async function check() {
      try {
        const next = JSON.parse(await GetPhoneApp())
        if (closed) return
        setApp(next)
        onShown(!!next.on)
      } catch {}
      timer = setTimeout(check, 2000)
    }
    check()
    return () => { closed = true; clearTimeout(timer) }
  }, [])

  if (!app?.on) return null
  const anywhere = remote && !!app.remote_url
  return (
    <>
      <label className="setting-label" style={{ marginTop: 16 }}>Step 1: Open the iPhone App</label>
      {app.error ? <p className="setting-hint">Could not start the iPhone app. {app.error}</p>
        : !app.running ? <p className="setting-hint">Starting…</p>
        : (
          <div className="pairing">
            <QRCodeSVG value={anywhere ? app.remote_url : app.url} size={168} level="M" marginSize={4} title="Code that opens the iPhone app" />
            <div className="pairing-text">
              {app.remote_url && (
                <div className="code-choice">
                  <button className={`drive-chip ${anywhere ? 'active' : ''}`} aria-pressed={anywhere} onClick={() => setRemote(true)}>Anywhere</button>
                  <button className={`drive-chip ${anywhere ? '' : 'active'}`} aria-pressed={!anywhere} onClick={() => setRemote(false)}>Home Wi-Fi only</button>
                </div>
              )}
              <p>Point your iPhone's <strong>Camera</strong> here to open Harbor in Expo Go.</p>
              {anywhere
                ? <p>This works at home and away, while <strong>Tailscale</strong> is connected on the iPhone.</p>
                : <p>This works on your home Wi-Fi, without Tailscale.</p>}
              <p>After the first time it is also in Expo Go's list of recent apps.</p>
            </div>
          </div>
        )}
    </>
  )
}

function SettingsModal({ settings, onSave, onClose }) {
  const [mediaFolder, setMediaFolder] = useState(settings.media_folder || '')
  const [moviesFolder, setMoviesFolder] = useState(settings.movies_folder || '')
  const [backupDest, setBackupDest]   = useState(settings.backup_dest || '')
  const [drives, setDrives]           = useState([])
  const [toolsDir, setToolsDir]       = useState(settings.tools_dir || '')
  const [saving, setSaving]           = useState(false)
  const [error, setError]             = useState(null)
  const [copied, setCopied]           = useState(false)
  const [phoneApp, setPhoneApp]       = useState(false) // this PC also opens the app
  const token = settings.api_token || ''

  useEffect(() => {
    GetBackupDrives().then(raw => {
      try { setDrives(JSON.parse(raw)) } catch {}
    })
  }, [])

  function copyToken() {
    navigator.clipboard.writeText(token).then(() => {
      setCopied(true)
      setTimeout(() => setCopied(false), 2000)
    })
  }

  async function pick(setter) {
    const p = await PickFolder()
    if (p) setter(p)
  }

  async function handleSave() {
    setSaving(true)
    setError(null)
    try {
      onSave(await call('POST', '/api/settings', {
        media_folder: mediaFolder,
        movies_folder: moviesFolder,
        backup_dest: backupDest,
        tools_dir: toolsDir,
      }))
    } catch (e) {
      setError(e.message)
    } finally {
      setSaving(false)
    }
  }

  return (
    <div className="modal-overlay" onClick={onClose}>
      <div className="modal" onClick={e => e.stopPropagation()}>
        <div className="modal-header">
          <span className="modal-title">Settings</span>
          <button className="modal-close" onClick={onClose}>✕</button>
        </div>

        <div className="modal-body">
          <label className="setting-label">Phone Media Folder</label>
          <div className="setting-row">
            <input className="setting-input" value={mediaFolder}
              onChange={e => setMediaFolder(e.target.value)} placeholder="C:\Photos" />
            <button className="setting-pick" onClick={() => pick(setMediaFolder)}>Browse</button>
          </div>

          <label className="setting-label" style={{ marginTop: 16 }}>Movies & TV Folder</label>
          <div className="setting-row">
            <input className="setting-input" value={moviesFolder}
              onChange={e => setMoviesFolder(e.target.value)} placeholder="D:\Movies" />
            <button className="setting-pick" onClick={() => pick(setMoviesFolder)}>Browse</button>
          </div>

          <label className="setting-label" style={{ marginTop: 16 }}>Backup Destination</label>
          <div className="setting-row">
            <input className="setting-input" value={backupDest}
              onChange={e => setBackupDest(e.target.value)} placeholder="E:\ or F:\Backup" />
            <button className="setting-pick" onClick={() => pick(setBackupDest)}>Browse</button>
          </div>
          {drives.length > 1 && (
            <div className="backup-drives">
              {drives.filter(d => d !== (mediaFolder.slice(0,3) || '')).map(d => (
                <button key={d} className={`drive-chip ${backupDest.startsWith(d) ? 'active' : ''}`}
                  onClick={() => setBackupDest(d)}>
                  {d}
                </button>
              ))}
            </div>
          )}
          <p className="setting-hint">Harbor will Robocopy your phone media here on demand. Use an external drive for best protection.</p>

          <label className="setting-label" style={{ marginTop: 16 }}>Tools Directory</label>
          <div className="setting-row">
            <input className="setting-input" value={toolsDir}
              onChange={e => setToolsDir(e.target.value)}
              placeholder="C:\Tools" />
            <button className="setting-pick" onClick={() => pick(setToolsDir)}>Browse</button>
          </div>
          <p className="setting-hint">The folder with exiftool.exe, its exiftool_files folder, and ffmpeg.exe. Close Harbor and start it again after changing it.</p>

          <PhoneAppCode onShown={setPhoneApp} />

          <label className="setting-label" style={{ marginTop: 16 }}>{phoneApp ? 'Step 2: Pair the App with This PC' : 'Pair iPhone'}</label>
          {phoneApp && <p className="setting-hint">Once is enough. Do this in the app, after step 1 has opened it.</p>}
          <PairingCode />

          <label className="setting-label" style={{ marginTop: 16 }}>Remote Access Token</label>
          <div className="setting-row">
            <input className="setting-input" value={token} readOnly style={{ fontFamily: 'monospace', fontSize: 12 }} />
            <button className="setting-pick" onClick={copyToken}>{copied ? 'Copied!' : 'Copy'}</button>
          </div>
          <p className="setting-hint">To pair without the camera, enter this token in the iPhone app under Manual.</p>
        </div>

        <div className="modal-footer">
          {error && <p className="setting-error footer-error" role="alert">{error}</p>}
          <button className="index-btn secondary" onClick={onClose}>Cancel</button>
          <button className="index-btn" onClick={handleSave} disabled={saving}>
            {saving ? 'Saving…' : 'Save'}
          </button>
        </div>
      </div>
    </div>
  )
}

// ── Sidebar ────────────────────────────────────────────────────────────────────

function Sidebar({ months, counts, albums, filter, onFilter, onCreateAlbum }) {
  const years = []
  const byYear = {}
  for (const b of months) {
    if (!byYear[b.year]) { byYear[b.year] = []; years.push(b.year) }
    byYear[b.year].push(b)
  }

  const [collapsed, setCollapsed] = useState({})
  const toggle = year => setCollapsed(c => ({ ...c, [year]: !c[year] }))
  const [naming, setNaming] = useState(false)
  const everything = !filter.year && !filter.favorite && !filter.album && !filter.undated

  return (
    <nav className="sidebar">
      <button
        className={`sidebar-all ${everything ? 'active' : ''}`}
        onClick={() => onFilter(EVERYTHING)}
      >
        All Photos
        <span className="sidebar-count">{counts?.total}</span>
      </button>
      <button
        className={`sidebar-all ${filter.favorite ? 'active' : ''}`}
        onClick={() => onFilter({ ...EVERYTHING, favorite: true })}
      >
        Favorites
        <span className="sidebar-count">♥</span>
      </button>
      <div className="sidebar-divider" />
      <div className="sidebar-heading">
        Albums
        <button title="New Album" aria-label="New Album" onClick={() => setNaming(true)}>+</button>
      </div>
      {naming && (
        <NameInput onSave={async name => { await onCreateAlbum(name); setNaming(false) }} onCancel={() => setNaming(false)} />
      )}
      {albums.map(album => (
        <button
          key={album.id}
          className={`sidebar-month sidebar-album ${filter.album === album.id ? 'active' : ''}`}
          onClick={() => onFilter({ ...EVERYTHING, album: album.id })}
        >
          <span className="sidebar-album-name" title={album.name}>{album.name}</span>
          <span className="sidebar-count">{album.items.length}</span>
        </button>
      ))}
      <div className="sidebar-divider" />
      {years.map(year => {
        const isOpen = !collapsed[year]
        const yearActive = filter.year === year && !filter.month
        return (
          <div key={year} className="sidebar-year-group">
            <button
              className={`sidebar-year ${yearActive ? 'active' : ''}`}
              onClick={() => { toggle(year); onFilter({ ...EVERYTHING, year }) }}
            >
              <span className="sidebar-chevron">{isOpen ? '▾' : '▸'}</span>
              {year}
            </button>
            {isOpen && byYear[year].map(b => {
              const monthActive = filter.year === year && filter.month === b.month
              return (
                <button
                  key={b.month}
                  className={`sidebar-month ${monthActive ? 'active' : ''}`}
                  onClick={() => onFilter({ ...EVERYTHING, year, month: b.month })}
                >
                  {MONTH_NAMES[b.month]}
                  <span className="sidebar-count">{b.count}</span>
                </button>
              )
            })}
          </div>
        )
      })}
      {counts?.undated > 0 && (
        <button
          className={`sidebar-year ${filter.undated ? 'active' : ''}`}
          title="Photos and videos that don't say when they were taken"
          onClick={() => onFilter({ ...EVERYTHING, undated: true })}
        >
          No Date
          <span className="sidebar-count">{counts.undated}</span>
        </button>
      )}
    </nav>
  )
}

// ── Takeout Modal ──────────────────────────────────────────────────────────────

// Everything the user should know about an import beyond the photos it adds.
function TakeoutReport({ status }) {
  const zips = status.failed_zips || []
  const files = status.failed_files || []
  const unsupported = Object.entries(status.unsupported || {})
  const unsupportedCount = unsupported.reduce((sum, [, n]) => sum + n, 0)

  return (
    <>
      {zips.length > 0 && (
        <div className="takeout-warning">
          <strong>{zips.length === 1 ? '1 ZIP file' : `${zips.length} ZIP files`} could not be read completely</strong>
          <ul>{zips.map(z => <li key={z.name}><b>{z.name}</b>: {z.reason}</li>)}</ul>
          <p>Download {zips.length === 1 ? 'it' : 'them'} again and repeat the import. Photos you already have are skipped.</p>
        </div>
      )}
      {files.length > 0 && (
        <div className="takeout-warning">
          <strong>{files.length === 1 ? '1 file' : `${files.length} files`} could not be copied</strong>
          <ul>{files.slice(0, 10).map(f => <li key={f}>{f}</li>)}</ul>
          {files.length > 10 && <p>The full list is in server.log.</p>}
        </div>
      )}
      {status.unsaved_details > 0 && (
        <div className="takeout-warning">
          <strong>{status.unsaved_details === 1 ? '1 photo is' : `${status.unsaved_details} photos are`} in your library, but without the details from Google</strong>
          <p>The date, location, favorite or albums could be missing. Run the same import again to add them. Nothing is copied twice.</p>
        </div>
      )}
      <ul className="takeout-notes">
        {(status.album_count > 0 || status.fav_count > 0) && (
          <li>Albums kept: {status.album_count}. Favourites kept: {status.fav_count}.</li>
        )}
        {status.detail_count > 0 && (
          <li>Files you already have that also get album, favourite or location details: {status.detail_count}</li>
        )}
        {status.other_count > 0 && (
          <li>{status.other_count} of the new files share a name and time with one you have, but the contents differ. Both are kept.</li>
        )}
        {unsupportedCount > 0 && (
          <li>{unsupportedCount} left out because Harbor can't show them yet: {unsupported.map(([ext, n]) => `${ext} (${n})`).join(', ')}</li>
        )}
        {status.trash_count > 0 && <li>{status.trash_count} left out because they are in Google's trash</li>}
        {status.empty_count > 0 && <li>{status.empty_count} left out because they are empty in the export</li>}
      </ul>
    </>
  )
}

function TakeoutModal({ onClose }) {
  const [status, setStatus] = useState(null)
  const [unfinished, setUnfinished] = useState('') // folder of an import that was cut short
  const pollRef = useRef(null)

  async function pickAndStart() {
    const folder = await PickFolder()
    if (!folder) return

    await start(folder)
  }

  async function start(folder) {
    try {
      await call('POST', '/api/takeout/start', { folder })
    } catch (e) { setStatus({ phase: 'error', error: e.message }); return }
    startPolling()
  }

  function startPolling() {
    if (pollRef.current) clearInterval(pollRef.current)
    pollRef.current = setInterval(async () => {
      const raw = await GetTakeoutStatus()
      const s = JSON.parse(raw)
      setStatus(s)
      if (s.phase === 'done' || s.phase === 'error' || s.phase === 'idle') {
        clearInterval(pollRef.current)
        pollRef.current = null
      }
    }, 800)
  }

  // An import keeps running when this window is closed, so pick it up again.
  useEffect(() => {
    let open = true
    GetTakeoutStatus().then(raw => {
      const s = JSON.parse(raw)
      if (!open || pollRef.current) return
      if (['idle', 'done', 'error'].includes(s.phase)) { setUnfinished(s.unfinished || ''); return }
      setStatus(s)
      startPolling()
    })
    return () => {
      open = false
      if (pollRef.current) clearInterval(pollRef.current)
    }
  }, [])

  async function handleConfirm() {
    await ConfirmTakeout()
    startPolling()
  }

  async function dropUnfinished() {
    try {
      await call('DELETE', '/api/takeout/unfinished')
      setUnfinished('')
    } catch (e) { setStatus({ phase: 'error', error: e.message }) }
  }

  async function handleCancel() {
    await CancelTakeout()
    clearInterval(pollRef.current)
    pollRef.current = null
    onClose()
  }

  const phase = status?.phase

  return (
    <div className="modal-overlay" onClick={phase === 'preview' ? undefined : onClose}>
      <div className="modal" onClick={e => e.stopPropagation()}>
        <div className="modal-header">
          <span className="modal-title">Import from Google Takeout</span>
          {(!phase || phase === 'done' || phase === 'error') && (
            <button className="modal-close" onClick={onClose}>✕</button>
          )}
        </div>

        <div className="modal-body">

          {/* Initial state — no job started yet */}
          {!phase && (
            <div className="takeout-start">
              <p className="takeout-desc">
                Select the folder containing your Google Takeout ZIP files.
                Harbor compares every photo with your library, then shows you
                what it found before it adds anything.
              </p>
              <p className="takeout-desc">Leave the ZIP files packed, as Google sent them.</p>
              {unfinished && (
                <div className="takeout-warning">
                  <strong>Your last import was not finished</strong>
                  <p>Harbor was closed while it copied photos from {unfinished}. Continue to add the rest. Nothing is copied twice.</p>
                  <button className="index-btn" style={{ marginTop: 10 }} onClick={() => start(unfinished)}>Continue Import</button>{' '}
                  <button className="index-btn secondary" onClick={dropUnfinished}>Don't Continue</button>
                </div>
              )}
              <button className={`index-btn ${unfinished ? 'secondary' : ''}`} style={{ marginTop: 16 }} onClick={pickAndStart}>
                Select Takeout Folder
              </button>
            </div>
          )}

          {/* Extracting / processing */}
          {(phase === 'extracting' || phase === 'processing') && (
            <div className="takeout-progress">
              <div className="spinner" />
              <p className="takeout-phase-label">
                {phase === 'extracting' ? 'Extracting ZIPs' : 'Comparing with your library'}
              </p>
              <p className="takeout-message">{status.message}</p>
              {status.total > 0 && (
                <div className="progress-bar">
                  <div className="progress-fill" style={{ width: `${(status.progress / status.total) * 100}%` }} />
                </div>
              )}
            </div>
          )}

          {/* Preview — waiting for confirmation */}
          {phase === 'preview' && (
            <div className="takeout-preview">
              <div className="preview-stat new">
                <span className="preview-num">{status.new_count}</span>
                <span className="preview-label">new photos and videos to add</span>
              </div>
              {status.fill_count > 0 && (
                <div className="preview-stat new">
                  <span className="preview-num">{status.fill_count}</span>
                  <span className="preview-label">empty files in your library to fill in</span>
                </div>
              )}
              {status.dup_count > 0 && (
                <div className="preview-stat dup">
                  <span className="preview-num">{status.dup_count}</span>
                  <span className="preview-label">already in your library, skipped</span>
                </div>
              )}
              <TakeoutReport status={status} />
            </div>
          )}

          {/* Importing */}
          {phase === 'importing' && (
            <div className="takeout-progress">
              <div className="spinner" />
              <p className="takeout-phase-label">Importing</p>
              <p className="takeout-message">{status.message}</p>
              {status.total > 0 && (
                <div className="progress-bar">
                  <div className="progress-fill" style={{ width: `${(status.progress / status.total) * 100}%` }} />
                </div>
              )}
            </div>
          )}

          {/* Done */}
          {phase === 'done' && (
            <>
              <p className="takeout-done">{status.message}</p>
              <TakeoutReport status={status} />
            </>
          )}

          {/* Error */}
          {phase === 'error' && (
            <>
              <p className="setting-error">{status.error}</p>
              <button className="index-btn" style={{ marginTop: 16 }} onClick={pickAndStart}>Select Another Folder</button>
            </>
          )}

        </div>

        {phase === 'preview' && (
          <div className="modal-footer">
            <button className="index-btn secondary" onClick={handleCancel}>Cancel</button>
            <button className="index-btn" onClick={handleConfirm} disabled={status.new_count + status.fill_count + status.detail_count === 0}>
              {status.new_count + status.fill_count > 0 ? `Import ${status.new_count + status.fill_count} files` : 'Save details'}
            </button>
          </div>
        )}

        {phase === 'done' && (
          <div className="modal-footer">
            <button className="index-btn" onClick={onClose}>Done</button>
          </div>
        )}
      </div>
    </div>
  )
}

// ── Notices ───────────────────────────────────────────────────────────────────

// Something the user should know, below the tabs.
function Notice({ children, plain, onClose }) {
  return (
    <div className={plain ? 'notice' : 'notice problem'} role={plain ? 'status' : 'alert'}>
      <span>{children}</span>
      {onClose && <button className="notice-close" aria-label="Close" onClick={onClose}>✕</button>}
    </div>
  )
}

// What an index run found, in one or two sentences.
function indexSummary({ indexed, left }) {
  const files = (n, one, many) => `${n.toLocaleString()} ${n === 1 ? one : many}`
  const unsupported = Object.entries(left?.unsupported || {})
  const parts = [
    left?.empty > 0 && files(left.empty, 'empty file', 'empty files'),
    unsupported.length > 0 && `${files(unsupported.reduce((sum, [, n]) => sum + n, 0), 'file', 'files')} Harbor can't show yet (${unsupported.map(([ext]) => ext).join(', ')})`,
    left?.failed > 0 && files(left.failed, 'file that could not be read', 'files that could not be read'),
  ].filter(Boolean)
  const folders = left?.folders || []
  return [
    indexed > 0 ? `${files(indexed, 'photo or video', 'photos and videos')} added.` : 'No new photos.',
    parts.length > 0 && `Left out: ${parts.join(', ')}.`,
    folders.length > 0 && `Windows doesn't let Harbor open ${folders.length === 1 ? folders[0] : `${folders.length} folders, such as ${folders[0]}`}.`,
  ].filter(Boolean).join(' ')
}

// ── Movies Tab ─────────────────────────────────────────────────────────────────

function MoviesTab({ settings, onOpenSettings }) {
  const [movies, setMovies]         = useState([])
  const [total, setTotal]           = useState(0)
  const [loading, setLoading]       = useState(true)
  const [loadingMore, setLoadingMore] = useState(false)
  const [indexing, setIndexing]     = useState(false)
  const [indexCount, setIndexCount] = useState(0)
  const [selected, setSelected]     = useState(null)
  const [problem, setProblem]       = useState(null)
  const pollRef = useRef(null)

  const hasFolder = !!settings?.movies_folder

  async function loadMovies() {
    if (!hasFolder) { setLoading(false); return }
    try {
      const raw = await GetMovies(0)
      const page = JSON.parse(raw)
      setMovies(page.items)
      setTotal(page.total)
    } catch {}
    setLoading(false)
  }

  async function loadMore() {
    setLoadingMore(true)
    try {
      const raw = await GetMovies(movies.length)
      const page = JSON.parse(raw)
      setMovies(prev => [...prev, ...page.items])
      setTotal(page.total)
    } finally {
      setLoadingMore(false)
    }
  }

  useEffect(() => { loadMovies() }, [hasFolder])

  useEffect(() => {
    const es = new EventSource('http://127.0.0.1:4242/api/events')
    es.onmessage = e => { if (e.data === 'movies-done') loadMovies() }
    return () => es.close()
  }, [])

  async function handleIndex() {
    if (pollRef.current) clearInterval(pollRef.current)
    setIndexing(true)
    setIndexCount(0)
    setProblem(null)
    try {
      await call('POST', '/api/movies/index')
    } catch (e) {
      setProblem(e.message)
      setIndexing(false)
      return
    }

    pollRef.current = setInterval(async () => {
      const raw = await GetMoviesStatus()
      const s = JSON.parse(raw)
      setIndexCount(s.indexed)
      if (s.status === 'done' || s.status === 'error') {
        clearInterval(pollRef.current)
        pollRef.current = null
        setIndexing(false)
        if (s.status === 'error') setProblem(s.error)
        loadMovies()
      }
    }, 1000)
  }

  const selectedIdx = selected ? movies.findIndex(m => m.id === selected.id) : -1
  const handlePrev = useCallback(() => {
    if (selectedIdx > 0) setSelected(movies[selectedIdx - 1])
  }, [selectedIdx, movies])
  const handleNext = useCallback(() => {
    if (selectedIdx < movies.length - 1) setSelected(movies[selectedIdx + 1])
  }, [selectedIdx, movies])

  const streamUrl = id => `http://127.0.0.1:4242/api/movies/stream/${id}`

  // No folder configured
  if (!hasFolder) {
    return (
      <div className="empty-state">
        <p className="empty-icon">🎬</p>
        <p className="empty-title">No Movies folder set</p>
        <p className="empty-sub">Set the path to your Movies &amp; TV folder in Settings.</p>
        <button className="index-btn" style={{ marginTop: 16 }} onClick={onOpenSettings}>
          Open Settings
        </button>
      </div>
    )
  }

  return (
    <div className="movies-pane">
      <div className="movies-toolbar">
        <span className="count">
          {!loading && `${movies.length} of ${total} titles`}
        </span>
        <button className="index-btn" onClick={handleIndex} disabled={indexing}>
          {indexing ? `Scanning… ${indexCount} files` : 'Scan Movies & TV'}
        </button>
      </div>

      {problem && <Notice onClose={() => setProblem(null)}>{problem}</Notice>}
      {loading && <p className="status">Loading…</p>}
      {!loading && movies.length === 0 && (
        <div className="empty-state">
          <p className="empty-icon">🎬</p>
          <p className="empty-title">No titles found</p>
          <p className="empty-sub">Click Scan to index your Movies &amp; TV folder.</p>
        </div>
      )}
      {!loading && movies.length > 0 && (
        <>
          <div className="movie-grid">
            {movies.map(m => (
              <div key={m.id} className="movie-card" onClick={() => setSelected(m)}>
                <div className="movie-thumb">
                  <img
                    src={`http://127.0.0.1:4242/api/movies/thumbnail/${m.id}`}
                    alt={m.filename}
                    onError={e => { e.currentTarget.style.display = 'none' }}
                  />
                  <span className="play-icon">▶</span>
                </div>
                <div className="movie-info">
                  <p className="movie-title" title={m.filename}>{stripExt(m.filename)}</p>
                  <p className="movie-meta">{formatSize(m.size)}</p>
                </div>
              </div>
            ))}
          </div>
          {movies.length < total && (
            <button
              className="index-btn"
              onClick={loadMore}
              disabled={loadingMore}
              style={{ margin: '20px auto', display: 'block' }}
            >
              {loadingMore ? 'Loading…' : `Load more (${total - movies.length} remaining)`}
            </button>
          )}
        </>
      )}

      {selected && (
        <Lightbox
          item={selected}
          items={movies}
          streamUrl={streamUrl}
          onClose={() => setSelected(null)}
          onPrev={handlePrev}
          onNext={handleNext}
        />
      )}
    </div>
  )
}

// ── App ────────────────────────────────────────────────────────────────────────

export default function App() {
  const [tab, setTab]               = useState('media')
  const [items, setItems]           = useState([])
  const [total, setTotal]           = useState(0)
  const [loading, setLoading]       = useState(true)
  const [loadingMore, setLoadingMore] = useState(false)
  const [indexing, setIndexing]     = useState(false)
  const [indexCount, setIndexCount] = useState(0)
  const [error, setError]           = useState(null)
  const [selected, setSelected]     = useState(null)
  const [months, setMonths]         = useState([])
  const [counts, setCounts]         = useState(null) // { total, undated }
  const [startProblem, setStartProblem] = useState('') // why the server is not running
  const [problems, setProblems]     = useState([]) // what keeps it from working fully
  const [result, setResult]         = useState(null) // of the last index run: { text, failed }
  const [filter, setFilter]         = useState(EVERYTHING)
  const [albums, setAlbums]         = useState([])
  const [settings, setSettings]     = useState(null)
  const [showSettings, setShowSettings] = useState(false)
  const [showTakeout, setShowTakeout]   = useState(false)
  const [backupStatus, setBackupStatus] = useState(null)
  const [backing, setBacking]           = useState(false)
  const [backupError, setBackupError]   = useState(null)
  const pollRef    = useRef(null)
  const backupPoll = useRef(null)
  // Event and timer callbacks outlive the render that created them, so they read
  // the current filter and loaded count from refs instead of stale state.
  const filterRef  = useRef(filter)
  const loadedRef  = useRef(0)
  const requestRef = useRef(0) // latest load; older responses are ignored

  function showItems(next, newTotal) {
    loadedRef.current = next.length
    setItems(next)
    setTotal(newTotal)
  }

  // Loads the current filter from the top, fetching at least `count` items.
  async function loadMedia(count = PAGE_SIZE, retries = 8) {
    const request = ++requestRef.current
    try {
      let next = []
      let page
      do {
        page = await mediaPage(filterRef.current, next.length)
        if (request !== requestRef.current) return
        next = [...next, ...page.items]
      } while (page.items.length > 0 && next.length < Math.min(count, page.total))
      showItems(next, page.total)
      setError(null)
      setLoading(false)
    } catch (e) {
      if (request !== requestRef.current) return
      if (retries > 0) setTimeout(() => {
        if (request === requestRef.current) loadMedia(count, retries - 1)
      }, 1000)
      else { setError("Harbor's server does not answer. Close Harbor and start it again. If that doesn't help, %APPDATA%\\Harbor\\server.log says why."); setLoading(false) }
    }
  }

  // Reloads in place: same filter, same number of pages.
  function refreshLibrary() {
    loadMedia(Math.max(PAGE_SIZE, loadedRef.current))
    loadMonths()
    loadAlbums()
    loadBackupStatus() // new photos are not in the backup yet
  }

  async function loadAlbums() {
    try { setAlbums((await call('GET', '/api/albums')).albums) } catch {}
  }

  async function createAlbum(name) {
    const { id } = await call('POST', '/api/albums', { name })
    await loadAlbums()
    handleFilter({ ...EVERYTHING, album: id })
  }

  async function setFavorite(item, favorite) {
    await call('POST', '/api/media/favorite', { ids: [item.id], favorite })
    const mark = i => (i?.id === item.id ? { ...i, favorite } : i)
    setItems(list => list.map(mark))
    setSelected(mark)
  }

  async function loadMore() {
    const request = ++requestRef.current
    setLoadingMore(true)
    try {
      const page = await mediaPage(filter, items.length)
      if (request === requestRef.current) showItems([...items, ...page.items], page.total)
    } finally {
      setLoadingMore(false)
    }
  }

  async function loadMonths() {
    try { setMonths(JSON.parse(await GetMonths())) } catch {}
    try { setCounts(await call('GET', '/api/counts')) } catch {}
  }

  async function loadProblems() {
    try { setProblems((await call('GET', '/api/problems')).problems) } catch {}
  }

  async function loadSettings() {
    try {
      const next = JSON.parse(await GetSettings())
      if (next.error) throw new Error(next.error)
      setSettings(next)
    } catch {
      setTimeout(loadSettings, 2000)
    }
  }

  async function loadBackupStatus() {
    try { setBackupStatus(JSON.parse(await GetBackupStatus())) } catch {}
  }

  useEffect(() => {
    loadMedia(); loadMonths(); loadAlbums(); loadSettings(); loadBackupStatus(); loadProblems()
    GetStartProblem().then(setStartProblem)
    GetTakeoutStatus().then(raw => { if (JSON.parse(raw).unfinished) setShowTakeout(true) }).catch(() => {})
  }, [])

  useEffect(() => {
    const es = new EventSource('http://127.0.0.1:4242/api/events')
    let timer = null
    // Photos added before this connection was made sent their event to nobody.
    es.onopen = () => { refreshLibrary(); loadProblems() }
    es.onmessage = e => {
      if (e.data === 'backup-done') { loadBackupStatus(); setBacking(false) }
      else if (e.data === 'problems') loadProblems()
      else if (e.data !== 'movies-done') {
        // A phone sync sends one event per file; refresh at most twice a second.
        if (!timer) timer = setTimeout(() => { timer = null; refreshLibrary() }, 500)
      }
    }
    return () => { clearTimeout(timer); es.close() }
  }, [])

  function handleFilter(f) {
    filterRef.current = f
    setFilter(f)
    setLoading(true)
    loadMedia()
  }

  async function handleIndex() {
    if (pollRef.current) clearInterval(pollRef.current)
    setIndexing(true)
    setIndexCount(0)
    setResult(null)
    try {
      await call('POST', '/api/index')
    } catch (e) {
      setResult({ text: e.message, failed: true })
      setIndexing(false)
      return
    }

    pollRef.current = setInterval(async () => {
      const raw = await GetIndexStatus()
      const s = JSON.parse(raw)
      setIndexCount(s.indexed)
      if (s.status === 'done' || s.status === 'error') {
        clearInterval(pollRef.current)
        pollRef.current = null
        setIndexing(false)
        setResult(s.status === 'error' ? { text: s.error, failed: true } : { text: indexSummary(s) })
        refreshLibrary()
        loadProblems()
      }
    }, 1000)
  }

  const selectedIdx = selected ? items.findIndex(i => i.id === selected.id) : -1
  const handlePrev = useCallback(() => {
    if (selectedIdx > 0) setSelected(items[selectedIdx - 1])
  }, [selectedIdx, items])
  const handleNext = useCallback(() => {
    if (selectedIdx < items.length - 1) setSelected(items[selectedIdx + 1])
  }, [selectedIdx, items])

  async function handleBackup() {
    setBacking(true)
    setBackupError(null)
    try {
      await call('POST', '/api/backup/start')
      // The backup-done event ends this.
    } catch (e) {
      setBackupError(e.message)
      setBacking(false)
    }
  }

  const openAlbum = albums.find(a => a.id === filter.album)
  const mediaStreamUrl = id => `http://127.0.0.1:4242/api/stream/${id}`

  if (startProblem) return (
    <div className="app">
      <div className="empty-state start-problem" role="alert">
        <p className="empty-title">Harbor could not start</p>
        <p className="empty-sub">{startProblem}</p>
      </div>
    </div>
  )

  return (
    <div className="app">
      <header className="header">
        <span className="logo">Harbor</span>
        <div className="header-right">
          {tab === 'media' && !loading && !error && (
            <span className="count">{items.length} of {total}</span>
          )}
          {tab === 'media' && (
            <>
              <button className="index-btn secondary" onClick={() => setShowTakeout(true)}>
                Google Takeout
              </button>
              {settings?.backup_dest ? (
                <button className="index-btn secondary backup-btn" onClick={handleBackup} disabled={backing || backupStatus?.status === 'running'}>
                  {(backing || backupStatus?.status === 'running') ? 'Backing up…' : `Back Up Now`}
                </button>
              ) : null}
              <button className="index-btn" onClick={handleIndex} disabled={indexing || !settings}>
                {indexing ? `Searching… ${indexCount} new` : 'Find New Photos'}
              </button>
            </>
          )}
          <button className="icon-btn" title="Settings" disabled={!settings} onClick={() => setShowSettings(true)}>⚙</button>
        </div>
      </header>

      <div className="tab-strip">
        <button className={`tab ${tab === 'media' ? 'active' : ''}`} onClick={() => setTab('media')}>
          Phone Media
        </button>
        <button className={`tab ${tab === 'movies' ? 'active' : ''}`} onClick={() => setTab('movies')}>
          Movies &amp; TV
        </button>
      </div>

      {problems.map(p => <Notice key={p}>{p}</Notice>)}
      {tab === 'media' && result && <Notice plain={!result.failed} onClose={() => setResult(null)}>{result.text}</Notice>}
      {tab === 'media' && settings && counts?.total > 0 && (
        <BackupBar settings={settings} status={backupStatus} error={backupError} onSettings={() => setShowSettings(true)} />
      )}

      <div className="body">
        {tab === 'media' && (
          <Sidebar months={months} counts={counts} albums={albums} filter={filter} onFilter={handleFilter} onCreateAlbum={createAlbum} />
        )}

        {tab === 'media' && (
          <main className="main">
            {openAlbum && (
              <AlbumBar key={openAlbum.id} album={openAlbum} onChanged={loadAlbums}
                onDeleted={() => { loadAlbums(); handleFilter(EVERYTHING) }} />
            )}
            {loading && <p className="status">Loading…</p>}
            {error && <p className="status error">{error}</p>}
            {!loading && !error && items.length === 0 && (
              <p className="status">
                {filter.favorite ? 'No favorites yet. Open a photo and click the heart.'
                  : filter.album ? 'This album is empty. Open a photo and click Albums to add it.'
                  : filter.undated ? 'Every photo has a date.'
                  : counts?.total > 0 ? 'Nothing here.'
                  : `No photos yet. Copy some into ${settings?.media_folder || 'your photo folder'}, or choose another folder in Settings.`}
              </p>
            )}
            {!loading && !error && items.length > 0 && (
              <>
                <div className="grid">
                  {items.map(item => (
                    <div key={item.id} className="card" onClick={() => setSelected(item)}>
                      <div className="card-thumb">
                        <img
                          src={thumbnailUrl(item.id)}
                          alt={item.filename}
                          onError={e => { e.currentTarget.style.display = 'none' }}
                        />
                        {isVideo(item.filename) && <span className="play-icon">▶</span>}
                        {item.duration > 0 && <span className="video-length">{formatLength(item.duration)}</span>}
                        {item.favorite && <span className="card-heart" title="Favorite">♥</span>}
                      </div>
                      <div className="card-info">
                        <p className="card-name" title={item.filename}>{item.filename}</p>
                        <p className="card-date">{formatDate(item.date_taken)}</p>
                        {item.model && <p className="card-camera">{item.model}</p>}
                      </div>
                    </div>
                  ))}
                </div>
                {items.length < total && (
                  <button
                    className="index-btn"
                    onClick={loadMore}
                    disabled={loadingMore}
                    style={{ margin: '20px auto', display: 'block' }}
                  >
                    {loadingMore ? 'Loading…' : `Load more (${total - items.length} remaining)`}
                  </button>
                )}
              </>
            )}
          </main>
        )}

        {tab === 'movies' && (
          <MoviesTab settings={settings} onOpenSettings={() => setShowSettings(true)} />
        )}
      </div>

      {tab === 'media' && selected && (
        <Lightbox
          item={selected}
          items={items}
          streamUrl={mediaStreamUrl}
          onClose={() => setSelected(null)}
          onPrev={handlePrev}
          onNext={handleNext}
          actions={<ViewerActions key={`actions-${selected.id}`} item={selected} albums={albums} onFavorite={setFavorite} onAlbumsChanged={loadAlbums} />}
        />
      )}

      {showTakeout && (
        <TakeoutModal onClose={() => setShowTakeout(false)} />
      )}

      {showSettings && settings && (
        <SettingsModal
          settings={settings}
          onSave={s => { setSettings(s); setShowSettings(false); setBackupError(null); setResult(null); loadBackupStatus(); loadProblems() }}
          onClose={() => setShowSettings(false)}
        />
      )}
    </div>
  )
}

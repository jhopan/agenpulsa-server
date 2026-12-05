# AgenPulsa Server

Core order pulsa/paket kuota isipulsa.web.id sebagai HTTP server + web admin. Dibangun ulang dengan Go (HTTP helper + SQLite + stdlib), terpisah dari client (bot Telegram lama di `../AgenPulsa/`, bot WA, Paypan).

## Konsep

```
agenpulsa-server (repo ini)
├── HTTP API      <- client: bot TG lama, bot WA, Paypan
├── Web admin     <- browser (embed, stdlib net/http)
├── Worker HTTP   <- queue 1 jalur, order isipulsa via helper/isip_api.py
├── Scheduler     <- jadwal harian/interval/sekali (WIB)
└── SQLite        <- catalog, orders, schedules, contacts, settings, api_keys
```

Server satu-satunya yang buka browser. Client hanya bicara API.

## Build & run

```bash
go build -o agenpulsa-server .
./agenpulsa-server          # default :8081, DB data/agenpulsa.db, jar cookie data/cookies.json
```

Env:
- `AP_PORT` (default 8081)
- `AP_DB` (default data/agenpulsa.db)
- `AP_COOKIES` (default `<dir AP_DB>/cookies.json`) — jar cookie isipulsa (JSON export Cookie-Editor, 0600)
- `PANWALLET_URL` / `PANWALLET_TOKEN` / `PANWALLET_BOT` — saldo pelanggan (opsional; kosong = fitur saldo mati, order QRIS tetap jalan)

Tanpa Chromium/CDP/Playwright: semua request isipulsa lewat `helper/isip_api.py` (Python + `requests`).

## Setup awal

1. Jalankan server, buka web admin → isi API key di kolom atas (tersimpan localStorage).
2. Insert key admin pertama lewat SQLite:

```sql
INSERT INTO api_keys(key,nama,boleh_order,boleh_admin) VALUES('KEY-ADMIN','admin',1,1);
INSERT INTO settings(key,value) VALUES('admin_key','KEY-ADMIN');
INSERT INTO settings(key,value) VALUES('paypan_secret','SECRET-SHARED');
```

3. Tambah katalog (POST /api/v1/catalog dengan key admin).

Auth admin: key cocok dengan settings `admin_key` (constant-time) ATAU ada di `api_keys` dengan `boleh_admin=1`.

## API v1

Header: `X-API-Key: <key>`

| Method | Path | Ket |
|---|---|---|
| GET | `/api/v1/catalog?all=1` | daftar katalog (all=1 termasuk nonaktif) |
| POST | `/api/v1/catalog` | upsert katalog (admin) |
| DELETE | `/api/v1/catalog/{id}` | hapus katalog (admin) |
| POST | `/api/v1/orders` | order langsung → antri. Body: `{catalog_id\|voucher, nomor, ref?, callback_url?, chat_id?}` |
| POST | `/api/v1/orders/pending` | order status `pending_payment` (flow paypan) |
| GET | `/api/v1/orders/{id}` | status order |
| GET | `/api/v1/orders?status=&limit=` | daftar order |
| GET | `/api/v1/status` | login + saldo + WIB + flag maintenance |
| GET | `/api/v1/report?days=1\|7\|30` | laporan sukses/gagal/modal/omzet/profit |
| GET | `/api/v1/maintenance` | flag jam rekap 23:40-00:35 WIB |
| GET | `/api/v1/saldo` | saldo PanWallet pelanggan (via `X-Client-Id`) + harga bayar saldo |
| POST | `/api/v1/beli` | pembelian manual admin (QRIS paypan, admin session) |
| GET/POST | `/api/v1/jadwal` | jadwal admin CRUD (harian/sekali/interval) |
| POST/DELETE | `/api/v1/jadwal/{id}/toggle`, `/api/v1/jadwal/{id}` | toggle/hapus jadwal |
| POST | `/api/v1/langganan` | pembelian terjadwal customer (publik, sekali-jalan, QRIS) |
| GET/POST/DELETE | `/api/v1/keys` (+ `/{key}`) | CRUD API key client |
| POST | `/webhook` | webhook Paypan `order.paid` (HMAC, tanpa API key) — PATH FIXUS, jangan pindah |

`ref` = idempotency key. Kirim ulang request dengan ref sama → balas order lama, tidak dobel order.

Contoh order:

```bash
curl -X POST http://localhost:8081/api/v1/orders \
  -H 'X-API-Key: KEY-CLIENT' -H 'Content-Type: application/json' \
  -d '{"catalog_id":1,"nomor":"62 877-1234 5678","ref":"wa-628123-1719999"}'
```

## Flow Paypan (QRIS)

Paypan production: `https://paypan.jhopan.my.id` (BLS token scope order di settings `paypan_token`, webhook secret di `paypan_secret`). Config bisa dari env `PAYPAN_BASE_URL/PAYPAN_TOKEN/PAYPAN_WEBHOOK_SECRET`.

1. Pembelian (manual admin `/api/v1/beli`, langganan customer `/api/v1/langganan`, atau client `POST /api/v1/orders/pending`) → order `pending_payment` + server panggil `POST /api/invoice` ke Paypan → simpan `invoice_id`, balas `pay_url`/`qr_url`/`total` ke pembayar.
2. Customer scan QR (total = price + kode unik 3 digit, expired 5 menit) → NotifListen di HP merchant tangkap notif GoPay → Paypan match by total → invoice `paid`.
3. Paypan kirim webhook:

```
POST /webhook
X-Paypan-Event: order.paid
X-Paypan-Signature: hex(hmac_sha256(raw_body, webhook_secret))
{"event":"order.paid","order":{"id":"...","price":...,"code":...,"total":...,"paid_at":...}}
```

4. Server verifikasi HMAC → cari order by `invoice_id` (idempoten: status bukan pending = ok) →
   - order manual/client: status → `queued`, worker eksekusi (buy ke isipulsa, saldo isipulsa kepotong)
   - order langganan: buat schedule sekali-jalan (tanggal+jam pilihan customer), status → `scheduled`; scheduler eksekusi 1x lalu auto-hapus
5. Invoice expired 5 menit tanpa bayar → order tetap pending_payment (bisa dibuat invoice baru).

Order gagal setelah bayar (maintenance/saldo agen habis): status failed + pesan jelas; refund via admin Paypan (catatan administratif, transfer manual).

## Saldo pelanggan (PanWallet)

Saldo TIDAK disimpan di server ini — pemiliknya PanWallet (service terpisah).
Server hanya klien: resolve identitas → cek saldo → `hold` → `capture`/`release`.

- Env (bootstrap): `PANWALLET_URL`, `PANWALLET_TOKEN` (token produk `agenpulsa`),
  `PANWALLET_BOT` (username bot saldo, default `panwalletbot`).
  Setelah jalan, semua dibaca LIVE dari settings DB (panel → Pengaturan → **Saldo
  PanWallet**): `panwallet_url`, `panwallet_token`, `panwallet_bot`,
  `panwallet_aktif` ("1"/"0"), `panwallet_min_topup`, `diskon_saldo` (global).
  Diskon per item: kolom `catalog.diskon_saldo` (0 = pakai global).
  Tombol **Test koneksi** memanggil `GET /api/v1/panwallet/check` (healthz + token).
- Identitas: `client_id` AgenPulsa (`tg:<chat_id>` / `wa:<jid>`) dipetakan ke
  provider PanWallet; `POST /v1/identity/resolve` mengembalikan
  `wallet_user_id` + `public_id` (telegram otomatis dibuatkan wallet).
- Bayar saldo: order dibuat dengan `bayar:"saldo"` → server `hold` dulu (saldo
  kurang = order TIDAK dibuat, balas 402 + `kurang`/`butuh`/`tersedia`/`topup_url`),
  lalu `capture` saat sukses / `release` saat gagal. `finalizeHold` idempoten
  (kunci `capture:<ref>` / `release:<ref>`) + sapu bersih di reconcile.
- Diskon saldo: `diskon_saldo` (rupiah, 0 = mati) — tidak pernah membuat harga
  menyentuh modal (`hitungDiskon`).
- **Top-up HANYA di bot Telegram PanWallet** (`panwallet_bot`, mis.
  `@panwalletbot`). Server & bot toko TIDAK pernah membuat QRIS top-up; semua
  pesan saldo-kurang menyertakan tautan `https://t.me/<bot>`.

## Guard bawaan

- **Maintenance 23:40-00:35 WIB**: order manual (client/admin) yang masuk window itu — atau 10 menit sebelumnya (≥23:30) — otomatis **dijadwalkan ke 00:37 WIB** (QRIS tetap boleh dibayar sekarang; `Pesan` order berisi `jadwal: {...}` → webhook membuat schedule, bukan queue). Worker tetap `cancelled` + pesan sebagai jaring terakhir kalau ada order yang nyangkut di window. Jadwal (harian/interval/sekali) tidak boleh jatuh di 23:40-00:35 — ditolak `validJadwal`.
- Harga naik: bila harga real-time > `harga_max` katalog → order batal.
- Login habis: order gagal dengan pesan jelas; cek `GET /api/v1/status`.
- Nomor dinormalisasi (`62 877-` → `0877...`) sebelum masuk order.
- **Provider**: prefix nomor harus cocok operator paket (katalog kolom `operator`);
  beda → order dibatalkan sebelum saldo kepotong.
- **Expire 5 menit**: order `pending_payment` lewat `created_at + 5m` → `failed`
  ("expired — tidak dibayar dalam 5 menit"). Murni server, TIDAK bergantung
  Paypan. Reconcile loop tiap 15 detik. Webhook `order.paid` yang datang
  setelah expire → order diproses ulang (bayar terlambat, jangan diamkan).
- **Limit order aktif**: maksimal 3 order aktif (`pending_payment`/`queued`/`running`)
  per **identitas user** (`client_id`: `tg:<chat_id>` / `wa:<jid>`) — BUKAN per IP
  (banyak user satu WiFi/NAT). Penuh → 429 "kamu masih punya 3 order aktif".
  Bot cek dulu: `GET /api/v1/order-status` → `{aktif, maks, bisa_order, order_pending}`.
- **Watchdog**: order `running` > 10 menit (server crash) → `failed` + notif
  Telegram. **TIDAK** di-retry (biar aman, admin beli manual).

## Channel notifikasi (2 channel)

| Channel | Tujuan | Isi | Setting |
|---|---|---|---|
| **Admin** | owner (privat) | lengkap: nomor, ref, modal, profit, pesan error | `bot_tg_token` + `bot_admin_id` (**whitelist**, pisah koma) + `bot_admin_thread_id` (topik, opsional) |
| **Publik** | testimoni/voice (bisa dibaca orang lain) | **tanpa nomor HP, ref, data pribadi** — cuma paket + harga + waktu | `bot_public_token` + `bot_public_chat_id` + `bot_public_thread_id` (topik, opsional) |

- **Whitelist admin**: notif lengkap hanya dikirim ke chat ID yang terdaftar di
  `bot_admin_id` (bisa banyak, pisah koma). Kalau bot admin kena add ke grup lain,
  chat itu TIDAK menerima notif karena bukan whitelist.

- Channel publik = bot token TERPISAH (bot testimoni). Default: **hanya
  transaksi selesai (success)** — bukan saat order masuk. Ganti via
  `notif_public_status` (pisah koma, mis. `success,failed`).
- **Supergrup = channel publik** (topik "Testimoni"). **Admin = chat pribadi**
  (`bot_admin_id` whitelist) — TIDAK kirim ke grup.
- Bot LAIN bisa push ke topik testimoni: `POST /api/v1/notify-public`
  `{"pesan":"..."}` — pesan otomatis disensor (nomor HP/ref dibuang).
- Keamanan: nomor HP/ref di-hardcode TIDAK dimasukin ke pesan publik. Label order
  yang kebetulan nyimpen nomor (mis. `LANGGANAN 0878... (sched-...)`) disensor
  `bersihkanNomor()`. Test: `TestNotifPublicTanpaNomor`.

## Stabilitas & monitoring

| Fitur | Detail |
|---|---|
| Timeout helper isipulsa | 120 detik + kill process group (order yg hang tak memblokir worker) |
| Claim order atomik | `PopNextQueued` claim `queued`→`running` dalam 1 transaksi (anti dobel-beli) |
| WAL checkpoint | `wal_autocheckpoint=1000` + checkpoint TRUNCATE tiap 5 menit (WAL tak membengkak) |
| Health check | `GET /health` (publik, tanpa API key) — status, uptime, ukuran DB/WAL, versi |
| Rate limit | 10 order / 5 menit per kunci; peta disapu tiap 5 menit |
| Backup Google Sheet | order dikirim ke Apps Script webhook tiap 10 menit (`sheet_backup_url`); template: `helper/sheet_backup_appsscript.js` |
| Log latency | `[ORDER #id] <status> durasi=...` tiap order selesai |
| Exec timeout | semua `exec.Command` punya batas waktu (goroutine leak) |

Endpoint health juga dipakai auto-ping: `https://agenpulsa.jhopan.my.id/health`.

## Rilis & update (GitHub Releases)

Repo punya **GitHub Actions** (`.github/workflows/release.yml`): push tag `v*`
→ test → build `linux/amd64` + `linux/arm64` → publish release.

```bash
git tag v1.2.0
git push origin v1.2.0
```

Artefak per release:
- `agenpulsa-server-linux-amd64` / `-arm64` (binary tunggal)
- `agenpulsa-server_<ver>_linux_amd64.tar.gz` / `_arm64.tar.gz` (binary + `web/` + `helper/`)
- `checksums.txt` (sha256)

**"Latest"** = release terbaru non-draft/non-prerelease (otomatis via `make_latest: true`).
Link stabil:
- semua versi: `https://github.com/jhopan/agenpulsa-server/releases`
- terbaru: `https://github.com/jhopan/agenpulsa-server/releases/latest`
- unduh langsung: `.../releases/latest/download/agenpulsa-server-linux-amd64`

**Install / update di server (tanpa Go):**

```bash
# install baru
curl -fsSL https://raw.githubusercontent.com/jhopan/agenpulsa-server/master/install.sh | bash
# update ke latest
curl -fsSL .../install.sh | bash -s -- update
# versi tertentu
curl -fsSL .../install.sh | bash -s -- update v1.2.0
```

`install.sh` = deteksi arsitektur → download paket → **backup binary lama** →
pasang systemd + `.env` (kalau belum ada) → pasang CLI `ap` → restart → cek
`/health` → **rollback otomatis** kalau gagal start.

**CLI `ap`** (`manage.sh` → `/usr/local/bin/ap`) — satu perintah untuk operasional:

| Perintah | Fungsi |
|---|---|
| `ap` | menu interaktif |
| `ap status` | service + versi + health + autostart |
| `ap start` / `stop` / `restart` | kontrol service |
| `ap log` | log terakhir + follow |
| `ap update [versi]` | update ke latest / versi tertentu (delegasi ke install.sh) |
| `ap version` / `ap health` | cek versi / `/health` |
| `ap backup` | backup DB (`.backup`, konsisten) + binary |
| `ap restore <file>` | restore DB (backup dulu otomatis) |
| `ap port <n>` | ganti port: update `.env` + restart, ingatkan tunnel |
| `ap config` | tampilkan config infra + runtime (tanpa secret) |
| `ap topic` | deteksi `chat_id` + `message_thread_id` via long-polling (kirim pesan di topik) |

**Ambil `message_thread_id` tanpa getUpdates manual**: `ap topic` long-polling
`getUpdates` (offset disimpan di `/tmp/.ap_topic_offset`), lalu cetak
`chat_id`/`message_thread_id`/tipe/judul. Kalau webhook bot aktif, getUpdates
diblokir → script berhenti & kasih instruksi hapus webhook. Kalau
`message_thread_id` kosong = pesan masuk di General, bukan topik.

**Update = NON-DESTRUKTIF.** `install.sh`/`ap update` tidak pernah menyentuh:
`data/` (SQLite + `cookies.json`), `.env` (port/path), service file.
Yang ditimpa hanya `web/`, `helper/`, dan binary. Backup binary disisakan 3
terbaru (sisanya dipangkas otomatis). Saat update, script melaporkan
config lama yang dipertahankan (port + path DB).

**Dua jalur akses (LAN vs CF tunnel)** — server sama, cuma alamat berbeda:

| Jalur | Alamat production | Pakai buat |
|---|---|---|
| **LAN** | `http://192.168.10.21:8800` | bot/klien di jaringan lokal (≈34 ms) |
| **Tunnel** | `https://agenpulsa.jhopan.my.id` | webhook paypan + client luar (≈539 ms) |

- Di web admin → Pengaturan → Integrasi ada 3 field: **URL LAN**, **URL CF Tunnel**, **URL server (umum)**.
- Tombol **🔍 Isi otomatis** isi LAN (auto-detect IP) + tunnel. IP dideteksi dari interface yang punya **default route** (`/proc/net/route`), bukan asal private range — server punya 2 NIC (wlan0 `.21` + wifi-usb `.186`).
- Endpoint `GET /api/v1/server-info` (API key) → `{lan_url, public_url, webhook_url, port, detected_lan}`.
- Setting DB: `server_url_lan`, `server_url_tunnel`, `server_url` (fallback).
- Bot WA/TG di LAN diarahkan ke URL LAN; webhook paypan tetap ke tunnel (wajib publik).

**Port produksi debian = `8800`** (bukan 8081/8082). Kalau ganti port, tiga
tempat harus sinkron:
1. `/opt/agenpulsa/.env` → `AP_PORT` (bisa via `ap port <n>`)
2. `/etc/cloudflared/agenpulsa.yml` → `service: http://127.0.0.1:<port>`
3. `systemctl restart agenpulsa-server cloudflare-agenpulsa`

Service `enabled` = auto-start saat boot, jadi `ap start` hanya perlu kalau
sengaja dimatikan.

**DUA release per tag** (pola sama dengan PanRouter):

| Release | Tag | Isi |
|---|---|---|
| Ber-versi | `v1.2.1` | build versi itu, catatan = commit sejak tag sebelumnya |
| **latest** | `latest` (digeser paksa tiap rilis) | build terbaru, **nama file stabil** |

Workflow melakukan: buat release `vX.Y.Z` → `git tag -f latest` +
`git push origin latest --force` → hapus release `latest` lama → buat ulang
release `latest` (`--latest`) berisi file bernama stabil:

```
agenpulsa-server-latest-linux-amd64.tar.gz
agenpulsa-server-latest-linux-arm64.tar.gz
checksums.txt
```

Kenapa nama stabil: URL `/releases/latest/download/<nama>` jadi tidak pernah
404 walau versi berganti. `install.sh` memakai URL ini untuk mode `update`
(tanpa argumen). Pin versi tetap bisa lewat `ap update v1.2.0` →
`/releases/download/v1.2.0/...`.

**Versi di binary**: di-inject via ldflags dari `internal/version`
(`Version`, `Commit`, `BuildDate`). Build lokal = `dev`.
Cek: `agenpulsa-server --version` atau `GET /health` field `version`.

Catatan deploy manual (tanpa release) tetap ada di `DEPLOY.md`.

## Verifikasi

```bash
go test ./...     # normalisasi nomor, parse harga, boundary maintenance, ref idempoten, API smoke
go vet ./...
```

Test hermetic: SQLite di t.TempDir + httptest, tanpa browser. Butuh Go 1.25.

## Batas lingkup (WAJIB dipatuhi)

Repo ini = **hanya agenpulsa-server**. Agent TIDAK BOLEH mengubah file di luar
lingkup ini (project lain, deploy tooling milik service lain, dsb). Kalau
masalah terdeteksi di project lain:

1. **JANGAN edit langsung** — cukup LAPOR: apa yang salah + file/line-nya +
   saran perbaikan, lalu biarkan user putuskan (atau dikerjakan di sesi
   project yang tepat).
2. Contoh lintasan yang pernah terjadi: bug `helper/isip_api.py` butuh
   playwright di debian → itu masih dalam repo ini (di-scope OK). Bandingkan:
   bug di `jhopanwabot` / `PayPan` / `tempmail` → LAPOR saja, jangan sentuh.

Lingkup aman (boleh edit):
- Semua file di repo ini (`internal/`, `web/`, `helper/`, `main*.go`, `AGENTS.md`, `DEPLOY.md`)

### Target deploy — ATURAN WAJIB

| Target | Host | Arsitektur | Port | Peran |
|---|---|---|---|---|
| **Staging** | `ssh root@192.168.10.22` (host alias `armbian-jhosua`) | ARM64 | 8081 | **Tempat pengujian** — semua perubahan diuji di sini dulu, bebas iterasi |
| **Production** | `ssh laptop-debian` | AMD64 | 8082 | **Production** (`agenpulsa.jhopan.my.id`) — deploy **HANYA kalau user menyuruh** |

- Deploy rutin / pengujian / iterasi → **staging armbian** (`./deploy.sh staging`).
- Deploy ke **debian (production) HANYA** setelah user eksplisit bilang "deploy ke production" / "deploy ke debian". Jangan pernah auto-deploy ke production.
- Service di masing-masing host: `agenpulsa-server.service` (DB `/opt/agenpulsa/data/agenpulsa.db`, jar cookie `/opt/agenpulsa/data/cookies.json`).
- Service TAMBAHAN di debian (jangan tomper): `cloudflare-agenpulsa.service` (tunnel `agenpulsa.jhopan.my.id`).
- DB runtime debian `/opt/agenpulsa/data/agenpulsa.db` (settings/katalog — via API atau SQL hati-hati)

Lingkup TERLARANG (lapor saja, jangan edit):
- `~/Documents/project/jhopanwabot/**` (project WA bot)
- `~/Documents/project/PayPan/**` (server paypan — paypan jangan disentuh)
- `~/Documents/project/TempMail*` / service tempmail (:8081 di debian)
- Service systemd MILIK LAIN di debian (tempmail, paypan, vaultwarden, vpn, camofox, dsb) — gak boleh stop/edit/restart
- VPS neva — sepenuhnya off-limits

## Status migrasi

- Server core: SKELETON JALAN (order engine HTTP, queue, scheduler, API, web admin, webhook paypan).
- Bot Telegram lama (`../AgenPulsa/`): TIDAK diubah, masih dipakai produksi. Nanti tgbot.py jadi client API ini.
- Login isipulsa = inject cookies (export Cookie-Editor) ke jar JSON — tanpa browser/VNC/CDP.
- Belum ada: order batch, retry callback, admin form UI (sekarang read-only). Paypan connector di sisi paypan belum dibuat.

## Layout

```
main.go              # bootstrap (embed web/, start worker + scheduler + API)
main_test.go         # test utama
web_test.go          # testWebFS embed + driver sqlite untuk test
web/index.html       # web admin (embed)
internal/db/         # db.go (Open, pragma WAL) + store.go (CRUD) + schema.sql (embed)
internal/engine/     # order/search/cekstatus via helper HTTP, queue worker, guard cookie
internal/scheduler/  # jadwal WIB harian/interval/sekali, loop 30 detik
internal/api/        # api.go (routes, auth API key) + paypan.go (webhook HMAC)
```

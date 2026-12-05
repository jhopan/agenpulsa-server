// Package api: HTTP API + web admin (stdlib net/http, frontend embed).
package api

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jhopan/agenpulsa-server/internal/db"
	"github.com/jhopan/agenpulsa-server/internal/engine"
	"github.com/jhopan/agenpulsa-server/internal/version"
)

type API struct {
	store    *db.Store
	eng      *engine.Engine
	web      fs.FS
	ppCfg    PaypanConfig
	ppClient *PaypanClient
	// pwClient: klien PanWallet (saldo pelanggan). Config live dari settings DB.
	pwClient *PanwalletClient
	// rate limit order (P6) + health (P7)
	orderLimiter *rateLimiter
	startedAt    time.Time
	version      string
}

func New(store *db.Store, eng *engine.Engine, webFS embed.FS) *API {
	sub, _ := fs.Sub(webFS, "web")
	// ENV = level infrastruktur saja (port, path). Config runtime (paypan dll)
	// murni dari settings DB via web admin — live, tanpa rebuild/restart.
	cfg := PaypanConfig{Timeout: 30 * time.Second}
	a := &API{
		store: store, eng: eng, web: sub, ppCfg: cfg, ppClient: NewPaypanClient(cfg),
		pwClient:     NewPanwalletClient(LoadPanwalletConfig()),
		orderLimiter: newRateLimiter(10, 5*time.Minute), // 10 order / 5 menit / kunci
		startedAt:    time.Now(),
		version:      version.String(),
	}
	// notif hasil order -> 2 channel:
	//  - admin  : lengkap (nomor, ref, modal, profit, pesan error)
	//  - publik : bersih (paket + harga + waktu, TANPA nomor/data pribadi)
	eng.Notifier = func(o db.Order, status, pesan string) {
		a.TgNotify(formatOrderNotif(&o, status, pesan))
		if a.notifPublicStatus(status) {
			a.TgNotifyPublic(formatOrderNotifPublic(&o, status, pesan))
		}
		// Order ber-saldo: hold harus dituntaskan sesuai hasil akhirnya
		// (capture kalau sukses, release kalau gagal). Status dari argumen,
		// bukan o.Status, karena salinan order belum ikut diperbarui.
		o.Status = status
		a.finalizeHold(&o)
	}
	// Cookie/sesi login invalid -> kabari admin SEKARANG (bukan nunggu
	// monitor 60 menit). Dipanggil dari: monitor cookie, monitor saldo,
	// dan setiap order yang gagal karena login. Rate-limit (max 1x/3 hari)
	// diurus di kirimCookieInvalid.
	eng.LoginInvalidNotifier = func(alasan string) {
		a.kirimCookieInvalid(alasan)
	}
	return a
}

// formatOrderNotif pesan Telegram utk hasil order berbayar.
func formatOrderNotif(o *db.Order, status, pesan string) string {
	emoji := map[string]string{
		"success": "✅", "failed": "❌", "cancelled": "🚫", "scheduled": "📅",
	}[status]
	nomor := o.Nomor
	if nomor == "" {
		nomor = "-"
	}
	msg := fmt.Sprintf(
		"%s *Order %s*\n\n📦 %s\n📱 %s\n💵 Harga: %s\n🔖 Ref: `%s`",
		emoji, strings.ToUpper(status), o.Label, nomor,
		"Rp "+strconv.FormatInt(o.HargaJual, 10), o.Ref,
	)
	if o.HargaJual > 0 && o.Modal > 0 && status == "success" {
		msg += fmt.Sprintf("\n💰 Modal: Rp %s · Profit: Rp %s",
			strconv.FormatInt(o.Modal, 10),
			strconv.FormatInt(o.HargaJual-o.Modal, 10))
	}
	if pesan != "" {
		msg += "\n\n" + pesan
	}
	return msg
}

// StartReconcile jalankan loop rekonsiliasi order pending_payment (goroutine).
// Webhook bisa hilang (firewall/retry habis) — polling ke Paypan jamin order
// gak nyangkut: paid -> proses, expired -> failed.
//
// JANGAN cek ppCfg di sini: config paypan itu live dari settings DB, jadi
// Enabled() hanya relevan kalo env/DB bener-bener kosong. Cek per-tick
// (liveCfg) supaya loop tetap hidup walau paypan disetel belakangan.
func (a *API) StartReconcile() {
	go func() {
		for {
			a.reconcileOnce()
			time.Sleep(15 * time.Second)
		}
	}()
}

// orderPayWindow: masa bayar order = 5 menit sejak order dibuat.
// Setelah itu order dianggap EXPIRED (gagal) — tidak dieksekusi, tidak nyangkut.
const orderPayWindow = 5 * time.Minute

// Toleransi expire: antara batas 5 menit dan batas toleransi, order yang
// paypan masih anggap "pending" ditunggu 2 menit lagi ( surrendered —
// notif bayar bisa telat sampai 10 detik). Setelah itu expire paksa.
const expireTolerance = 2 * time.Minute

// paypanInv: invoice dari Paypan. nil = gak ada invoice_id / Paypan gak
// bisa dihubungi (unknown).
func (a *API) paypanInv(o *db.Order) *PaypanInvoice {
	if o.InvoiceID == "" {
		return nil
	}
	inv, err := a.ppClient.GetInvoice(a.store, o.InvoiceID)
	if err != nil {
		return nil
	}
	return inv
}

// expirePending: order yang lewat 5 menit sejak dibuat -> failed (expired).
// Murni server (created_at + 5 menit), TIDAK bergantung Paypan untuk
// keputusannya. Paypan dicek cuma untuk safety:
//   - status "paid"         -> order diproses (bayar nyampe, webhook telat)
//   - status "pending"      -> tungguin sebentar (bentrok notif 10 detik)
//   - "unknown"/"expired"   -> expire; kalau "unknown" notif admin
//     (mungkin sudah dibayar -> perlu refund/buy manual)
func (a *API) expirePending(now time.Time) {
	pending, err := a.store.ListOrders("pending_payment", 200)
	if err != nil {
		return
	}
	for _, o := range pending {
		deadline := o.DeadlineUnix()
		if deadline == 0 || now.Unix() < deadline {
			continue // belum lewat 5 menit
		}
		// cek paypan: jangan buang order yang ternyata sudah dibayar
		inv := a.paypanInv(o)
		status := "unknown"
		if inv != nil {
			status = inv.Status
		}
		switch status {
		case "paid":
			log.Printf("[EXPIRE] order #%d ternyata SUDAH dibayar (webhook telat) -> diproses", o.ID)
			a.terimaPembayaranLate(o, inv.Total)
			continue
		case "pending":
			if now.Unix() < deadline+int64(expireTolerance.Seconds()) {
				continue // masih dalam toleransi — tunggu notif bayar
			}
		}
		// Paypan gak bisa dihubungi (atau order tanpa invoice) -> mungkin user
		// sudah bayar tapi notif belum masuk. Perlu dicek manual.
		perluCek := status == "unknown" && o.InvoiceID != ""
		// Update bersyarat: kalau order sudah diubah goroutine/tick lain,
		// jangan kirim notif lagi (anti notif dobel).
		ok, err := a.store.UpdateOrderStatusIf(o.ID, "pending_payment", "failed",
			"expired — tidak dibayar dalam 5 menit", "")
		if err != nil || !ok {
			continue
		}
		log.Printf("[EXPIRE] order #%d (ref %s) lewat 5 menit -> failed", o.ID, o.Ref)
		a.notifExpired(o, perluCek)
	}
}

// notifExpired: kabari admin order expired. perluCek=true kalau Paypan
// gak bisa dihubungi -> mungkin user SUDAH bayar, perlu refund / beli manual.
func (a *API) notifExpired(o *db.Order, perluCek bool) {
	judul := "⏰ *Order Expired* — tidak dibayar dalam 5 menit"
	if perluCek {
		judul = "⚠️ *Order Expired — PERLU CEK MANUAL*"
	}
	msg := judul + "\n\n" +
		"🔖 Ref: `" + o.Ref + "`\n" +
		"📱 Nomor: " + o.Nomor + "\n" +
		"📦 " + o.Label + "\n" +
		"💵 Harga: Rp " + strconv.FormatInt(o.HargaJual, 10) + "\n" +
		"🧾 Invoice: " + o.InvoiceID + "\n" +
		"🕐 Dibuat: " + o.CreatedAt + " WIB"
	if perluCek {
		msg += "\n\n" +
			"Paypan tidak bisa dihubungi saat order expire — *mungkin user sudah bayar*.\n" +
			"Cek invoice di admin Paypan. Kalau memang sudah paid → refund manual atau beli paket manual ke nomor tsb."
	} else {
		msg += "\n\n" +
			"Pelanggan belum bayar — tidak ada dana masuk, tidak perlu refund.\n" +
			"Kalau mau, suruh order ulang."
	}
	a.TgNotify(msg)
}

// terimaPembayaranLate: order yang dibayar setelah expire -> diproses ulang
// (customer udah bayar, gak boleh diamkan).
func (a *API) terimaPembayaranLate(o *db.Order, total int64) {
	_ = a.store.UpdateOrderStatus(o.ID, "pending_payment", "", "")
	o.Status = "pending_payment"
	a.terimaPembayaran(o, total)
	a.TgNotify("✅ *Order dibayar terlambat* (setelah expired)\n\n" +
		"🔖 Ref: `" + o.Ref + "`\n" +
		"📱 Nomor: " + o.Nomor + "\n" +
		"📦 " + o.Label + "\n" +
		"Order diproses ulang — tidak perlu refund.")
}

// ExpirePendingForTest: ekspos expirePending buat test (tanpa start loop).
func (a *API) ExpirePendingForTest() { a.expirePending(time.Now()) }

func (a *API) reconcileOnce() {
	now := time.Now()

	// 1) EXPIRE: lewat 5 menit sejak order dibuat -> failed. Murni server,
	//    tidak bergantung Paypan sama sekali.
	a.expirePending(now)

	// 2) cek Paypan untuk order yang MASIH dalam masa bayar (webhook hilang
	//    -> polling jaring pengaman). Kalau paid -> proses.
	pending, err := a.store.ListOrders("pending_payment", 200)
	if err != nil {
		return
	}
	for _, o := range pending {
		if o.InvoiceID == "" {
			continue
		}
		inv, err := a.ppClient.GetInvoice(a.store, o.InvoiceID)
		if err != nil {
			continue // paypan gak bisa dihubungi — coba lagi tick berikutnya
		}
		if inv.Status == "paid" {
			a.terimaPembayaran(o, inv.Total)
		}
		// pending / expired: biarkan — expired ditangani expirePending
	}

	// 3) Tuntaskan hold order ber-saldo yang belum selesai (capture/release).
	//    Jaring pengaman: menangkap order cancelled oleh guard maintenance yang
	//    tidak lewat notifier, dan proses yang mati tepat sebelum PanWallet dipanggil.
	a.finalizeHoldTertunda()
}

// terimaPembayaran proses order yang dibayar (dari webhook ATAU reconcile).
// Langganan -> buat jadwal sekali-jalan; lainnya -> queue untuk dibeli.
func (a *API) terimaPembayaran(o *db.Order, total int64) {
	if o.Sumber == "langganan" || hasJadwalDetail(o.Pesan) {
		if err := a.langgananAktifkan(o); err != nil {
			_ = a.store.UpdateOrderStatus(o.ID, "pending_payment",
				"paid tapi gagal buat jadwal: "+err.Error()+" - butuh cek manual", "")
			return
		}
		return
	}
	_ = a.store.UpdateOrderStatus(o.ID, "queued",
		"pembayaran diterima (paypan invoice "+o.InvoiceID+", total "+strconv.FormatInt(total, 10)+")", "")
	a.eng.Wake()
}

// StartCookieReminder loop per 30 menit: kalau umur cookies >= 3 hari, catat
// peringatan (log) MAKS 1x per hari — key notif = tanggal WIB. Bot Telegram
// yang baca & kirim notif ke admin. Reset otomatis saat inject cookies baru.
func (a *API) StartCookieReminder() {
	go func() {
		for {
			a.cookieReminderTick()
			time.Sleep(30 * time.Minute)
		}
	}()
}

func (a *API) cookieReminderTick() {
	umur := a.cookieUmurJam()
	if umur < cookieReminderJam {
		return
	}
	hari := int(umur / 24)
	hariIni := db.NowWIB().Format("2006-01-02")
	if a.store.GetSetting("cookie_notif_sent", "") == hariIni {
		return // sudah dikirim hari ini — jangan spam
	}
	pesan := fmt.Sprintf(
		"Cookies isipulsa sudah %d hari (umur >= 3 hari). Inject cookies baru di web admin -> Akun Login supaya sesi gak mati mendadak.",
		hari)
	log.Printf("[COOKIE REMINDER] %s", pesan)
	_ = a.store.SetSetting("cookie_notif_sent", hariIni)
	a.TgNotify("🍪 *Reminder Cookies*\n\n" + pesan)
}

// cookieStatus status reminder cookies untuk bot Telegram (poll).
func (a *API) cookieStatus(w http.ResponseWriter, r *http.Request) {
	umur := a.cookieUmurJam()
	sudahKirim := a.store.GetSetting("cookie_notif_sent", "") == db.NowWIB().Format("2006-01-02")
	extra := a.cookieStatusExtra()
	writeJSON(w, 200, map[string]any{
		"umur_jam":               umur,
		"umur_hari":              int(umur / 24),
		"reminder":               umur >= cookieReminderJam,
		"sudah_dikirim_hari_ini": sudahKirim,
		"pesan":                  a.cookiePesan(umur),
		"expire_unix":            extra.ExpireUnix,
		"expire_wib":             extra.ExpireWIB,
		"sisa_hari":              extra.SisaHari,
		"jumlah_cookie":          extra.JumlahCookie,
	})
}

func (a *API) Routes() http.Handler {
	mux := http.NewServeMux()

	// Web admin: dashboard (perlu admin) + login page (publik).
	mux.HandleFunc("GET /admin", func(w http.ResponseWriter, r *http.Request) {
		if !a.adminKey(r) && !a.sessionAdmin(r) {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		a.serveFile(w, "index.html")
	})
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		a.serveFile(w, "login.html")
	})
	mux.Handle("GET /", http.FileServerFS(a.web))

	// API v1 (API key). needAdmin=true untuk operasi ubah katalog.
	mux.HandleFunc("GET /api/v1/catalog", a.auth(false, a.listCatalog))
	mux.HandleFunc("POST /api/v1/catalog", a.auth(true, a.upsertCatalog))
	mux.HandleFunc("DELETE /api/v1/catalog/{id}", a.auth(true, a.deleteCatalog))

	mux.HandleFunc("POST /api/v1/orders", a.auth(false, a.limitActiveOrder(a.createOrder)))
	mux.HandleFunc("GET /api/v1/orders/{id}", a.auth(false, a.getOrder))
	mux.HandleFunc("GET /api/v1/orders", a.auth(false, a.listOrders))
	mux.HandleFunc("DELETE /api/v1/orders", a.auth(true, a.hapusHistory))
	mux.HandleFunc("POST /api/v1/orders/pending", a.auth(false, a.limitActiveOrder(a.createPending))) // flow paypan
	// Langganan (jadwal sekali) juga dibatasi.
	mux.HandleFunc("POST /api/v1/langganan", a.limitActiveOrder(a.langgananBaru))

	mux.HandleFunc("GET /api/v1/status", a.auth(false, a.status))
	// Saldo pelanggan di PanWallet + harga kalau bayar pakai saldo (bot: tombol pilihan bayar).
	mux.HandleFunc("GET /api/v1/saldo", a.auth(false, a.panwalletSaldo))
	mux.HandleFunc("GET /api/v1/panwallet/check", a.auth(true, a.panwalletCheck))
	mux.HandleFunc("GET /api/v1/report", a.auth(false, a.report))
	mux.HandleFunc("GET /api/v1/maintenance", a.auth(false, a.maintenance))
	mux.HandleFunc("GET /api/v1/cookie-status", a.auth(false, a.cookieStatus)) // bot TG poll
	mux.HandleFunc("POST /api/v1/tes-bot", a.auth(true, a.tesBot))             // tes notif (admin)

	// Akun isipulsa + pengaturan (admin via session/API key, gate di handler).
	mux.HandleFunc("GET /api/v1/account", a.auth(false, a.account))
	mux.HandleFunc("POST /api/v1/account/relogin", a.auth(true, a.gantiAkun))
	mux.HandleFunc("POST /api/v1/account/cookies", a.auth(true, a.importCookies))
	mux.HandleFunc("POST /api/v1/account/username", a.auth(true, a.simpanUsername))
	mux.HandleFunc("GET /api/v1/settings", a.auth(true, a.getSettings))
	mux.HandleFunc("POST /api/v1/settings", a.auth(true, a.setSettings))
	// Alamat server: LAN (cepat, buat bot/klien lokal) + publik (CF tunnel).
	// auth(false) = API key apa pun boleh (cuma URL, bukan secret) — bot perlu
	// buat cek alamat tanpa punya izin admin.
	mux.HandleFunc("GET /api/v1/server-info", a.auth(false, a.handleServerInfo))
	// Tes webhook: server yang memanggil (browser HTTPS gak boleh mixed content).
	mux.HandleFunc("POST /api/v1/tes-webhook", a.auth(true, a.handleTesWebhook))
	mux.HandleFunc("GET /api/v1/keys", a.auth(true, a.listKeys))
	mux.HandleFunc("POST /api/v1/keys", a.auth(true, a.tambahKey))
	mux.HandleFunc("DELETE /api/v1/keys/{key}", a.auth(true, a.hapusKey))
	mux.HandleFunc("GET /api/v1/search", a.auth(true, a.searchPaket))

	// Pembelian manual + jadwal (admin web).
	mux.HandleFunc("POST /api/v1/beli", a.auth(true, a.beliManual))
	mux.HandleFunc("GET /api/v1/jadwal", a.auth(true, a.jadwalList))
	mux.HandleFunc("POST /api/v1/jadwal", a.auth(true, a.jadwalAdd))
	mux.HandleFunc("POST /api/v1/jadwal/{id}/toggle", a.auth(true, a.jadwalToggle))
	mux.HandleFunc("DELETE /api/v1/jadwal/{id}", a.auth(true, a.jadwalDelete))

	// Kontak pelanggan (nomor sering dipakai admin) — admin web.
	mux.HandleFunc("GET /api/v1/contacts", a.auth(true, a.listContacts))
	mux.HandleFunc("POST /api/v1/contacts", a.auth(true, a.simpanContact))
	mux.HandleFunc("DELETE /api/v1/contacts/{nama}", a.auth(true, a.hapusContact))

	// Health check publik (auto-ping / monitoring) — tanpa API key.
	mux.HandleFunc("GET /health", a.health)
	// Status antrian order untuk bot (cek via API): berapa order aktif lokasi ini.
	mux.HandleFunc("GET /api/v1/order-status", a.auth(false, a.orderStatus))
	// Push notif ke channel publik (topik testimoni) — buat bot LAIN (WA, script).
	// Pesan otomatis disensor (nomor HP/ref dibuang) sebelum dikirim.
	mux.HandleFunc("POST /api/v1/notify-public", a.auth(false, a.pushNotifPublic))

	// Paypan webhook (HMAC, tanpa API key).
	mux.HandleFunc("POST /webhook", a.paypanWebhook)

	// Login admin (username/password -> session cookie).
	mux.HandleFunc("POST /api/login", a.login)
	mux.HandleFunc("POST /api/logout", a.logout)
	mux.HandleFunc("GET /api/me", a.me)

	return mux
}

// ---------- auth ----------

type keyPerm struct {
	key   *db.APIKey
	admin bool
}

func (a *API) adminKey(r *http.Request) bool {
	k := r.Header.Get("X-API-Key")
	if k == "" {
		return false
	}
	// Admin via env key sederhana (bootstrap).
	envKey := a.store.GetSetting("admin_key", "")
	if envKey == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(k), []byte(envKey)) == 1
}

func (a *API) auth(needAdmin bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.adminKey(r) || a.sessionAdmin(r) {
			next(w, r)
			return
		}
		k, err := a.store.CheckAPIKey(r.Header.Get("X-API-Key"))
		if err != nil {
			jsonErr(w, 401, "API key tidak valid")
			return
		}
		if needAdmin && !k.BolehAdmin {
			jsonErr(w, 403, "butuh key admin")
			return
		}
		if !needAdmin && !k.BolehOrder && !k.BolehAdmin {
			jsonErr(w, 403, "key tidak punya izin order")
			return
		}
		next(w, r)
	}
}

// ---------- helpers ----------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func jsonErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func readBody[T any](r *http.Request) (*T, error) {
	var v T
	if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
		return nil, err
	}
	return &v, nil
}

// NormalizeNomor: 62/+62/spasi/strip -> 08...
func NormalizeNomor(text string) string {
	var b strings.Builder
	for _, c := range text {
		if c >= '0' && c <= '9' {
			b.WriteRune(c)
		}
	}
	d := b.String()
	if strings.HasPrefix(d, "62") {
		d = "0" + d[2:]
	}
	if !strings.HasPrefix(d, "08") || len(d) < 10 || len(d) > 15 {
		return ""
	}
	return d
}

// ---------- handlers ----------

func (a *API) listCatalog(w http.ResponseWriter, r *http.Request) {
	items, err := a.store.ListCatalog(r.URL.Query().Get("all") != "1")
	if err != nil {
		jsonErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, items)
}

func (a *API) upsertCatalog(w http.ResponseWriter, r *http.Request) {
	it, err := readBody[db.CatalogItem](r)
	if err != nil {
		jsonErr(w, 400, err.Error())
		return
	}
	id, err := a.store.UpsertCatalog(it)
	if err != nil {
		jsonErr(w, 500, err.Error())
		return
	}
	it.ID = id
	writeJSON(w, 200, it)
}

func (a *API) deleteCatalog(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := a.store.DeleteCatalog(id); err != nil {
		jsonErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

type orderReq struct {
	Voucher     string `json:"voucher"`
	CatalogID   int64  `json:"catalog_id"`
	Nomor       string `json:"nomor"`
	Ref         string `json:"ref"`
	Sumber      string `json:"sumber"`
	ChatID      string `json:"chat_id"`
	CallbackURL string `json:"callback_url"`
	ClientID    string `json:"client_id"` // identitas user: tg:<chat_id> / wa:<jid>
	Bayar       string `json:"bayar"`     // "" (QRIS) atau "saldo" (saldo PanWallet)
}

func (a *API) buildOrder(req *orderReq, defaultSumber string, clientID string) (*db.Order, error) {
	nomor := NormalizeNomor(req.Nomor)
	if nomor == "" {
		return nil, fmt.Errorf("nomor tidak valid (butuh format 08xxx / 62xxx)")
	}
	o := &db.Order{
		Ref:         req.Ref,
		Nomor:       nomor,
		CatalogID:   req.CatalogID,
		Status:      "queued",
		Sumber:      defaultSumber,
		ClientID:    clientID,
		ChatID:      req.ChatID,
		CallbackURL: req.CallbackURL,
	}
	if req.Sumber != "" {
		o.Sumber = req.Sumber
	}
	// Resolusi dari voucher / catalog_id.
	if req.CatalogID > 0 {
		it, err := a.store.GetCatalog(req.CatalogID)
		if err != nil {
			return nil, fmt.Errorf("katalog #%d tidak ada", req.CatalogID)
		}
		o.Label = it.Label
		o.Modal = it.HargaMax
		o.HargaJual = it.HargaJual
	} else if req.Voucher != "" {
		// Cari di katalog by voucher.
		items, _ := a.store.ListCatalog(false)
		for _, it := range items {
			if it.Voucher == req.Voucher {
				o.CatalogID = it.ID
				o.Label = it.Label
				o.Modal = it.HargaMax
				o.HargaJual = it.HargaJual
				break
			}
		}
		if o.CatalogID == 0 {
			o.Label = "voucher " + req.Voucher
		}
	} else {
		return nil, fmt.Errorf("butuh catalog_id atau voucher")
	}
	return o, nil
}

func (a *API) createOrder(w http.ResponseWriter, r *http.Request) {
	req, err := readBody[orderReq](r)
	if err != nil {
		jsonErr(w, 400, err.Error())
		return
	}
	// Idempotensi: ref sama -> balas order lama.
	bolehModal := a.RequesterBolehLihatModal(r)
	if req.Ref != "" {
		if exist, _ := a.store.GetOrderByRef(req.Ref); exist != nil {
			if bolehModal {
				writeJSON(w, 200, exist)
			} else {
				writeJSON(w, 200, orderToView(exist))
			}
			return
		}
	}
	// Jam rekap/10 menit sebelumnya: order manual langsung dijadwalkan 00:37
	// WIB (worker akan membatalkannya kalau diantre di window rekap).
	jadwalRekap := pakaiJadwalRekap(apiNow())
	o, err := a.buildOrder(req, "api", a.clientID(r))
	if err != nil {
		jsonErr(w, 400, err.Error())
		return
	}
	if o.Ref == "" {
		o.Ref = "api-" + randomHex(8)
	}
	if jadwalRekap {
		a.jadwalkanOrderRekap(w, o)
		return
	}
	if err := a.eng.Enqueue(o); err != nil {
		jsonErr(w, 500, err.Error())
		return
	}
	fresh, _ := a.store.GetOrderByRef(o.Ref)
	if bolehModal {
		writeJSON(w, 202, fresh)
	} else {
		writeJSON(w, 202, orderToView(fresh))
	}
}

// createPending: order status pending_payment (menunggu webhook paypan).
func (a *API) createPending(w http.ResponseWriter, r *http.Request) {
	req, err := readBody[orderReq](r)
	if err != nil {
		jsonErr(w, 400, err.Error())
		return
	}
	if req.Ref == "" {
		req.Ref = "pend-" + randomHex(8)
	}
	if exist, _ := a.store.GetOrderByRef(req.Ref); exist != nil {
		if a.RequesterBolehLihatModal(r) {
			writeJSON(w, 200, exist)
		} else {
			writeJSON(w, 200, orderToView(exist))
		}
		return
	}
	// Jam rekap: order manual tetap boleh BAYAR sekarang, tapi otomatis
	// dijadwalkan 00:37 WIB (biar tidak dibatalkan worker setelah dibayar).
	nowWIB := apiNow()
	jadwalRekap := pakaiJadwalRekap(nowWIB)
	jadwalDetail, jadwalInfo := "", map[string]string{}
	if jadwalRekap {
		jadwalDetail, jadwalInfo = jadwalRekapDetail(nowWIB)
	}
	o, err := a.buildOrder(req, "paypan", a.clientID(r))
	if req.ClientID != "" {
		o.ClientID = req.ClientID
	}
	if err != nil {
		jsonErr(w, 400, err.Error())
		return
	}
	// Bayar pakai saldo PanWallet: saldo dikunci SEKARANG, lalu order langsung
	// masuk antre — tanpa invoice QRIS dan tanpa deadline bayar.
	if strings.EqualFold(strings.TrimSpace(req.Bayar), "saldo") {
		if jadwalRekap {
			// Hold saldo tidak boleh menginap sampai 00:37 -> sarankan jadwal.
			saranJadwalResponse(w, nowWIB,
				"Pembayaran saldo tidak bisa dijadwalkan otomatis saat jam rekap.")
			return
		}
		o.Sumber = "saldo"
		if err := a.saldoHold(o); err != nil {
			// Saldo kurang: kirim angka + tautan top-up (bot PanWallet) supaya
			// bot toko bisa menampilkan tombol, bukan cuma teks.
			var kurang *SaldoKurangError
			if errors.As(err, &kurang) {
				writeJSON(w, 402, map[string]any{
					"error":       err.Error(),
					"butuh":       kurang.Butuh,
					"tersedia":    kurang.Tersedia,
					"kurang":      kurang.Butuh - kurang.Tersedia,
					"topup_bot":   "@" + a.panwalletBotUsername(),
					"topup_url":   a.panwalletBotURL(),
					"min_topup":   minTopupPanwallet,
					"topup_pesan": a.pesanTopup(kurang.Butuh - kurang.Tersedia),
				})
				return
			}
			jsonErr(w, 402, err.Error())
			return
		}
		o.Status = "queued"
		if err := a.eng.Enqueue(o); err != nil {
			// Jangan tinggalkan saldo pelanggan terkunci gara-gara gagal simpan.
			_ = a.pwClient.Release(a.store, o.HoldID, "release:"+o.Ref)
			jsonErr(w, 500, err.Error())
			return
		}
		fresh, _ := a.store.GetOrderByRef(o.Ref)
		writeJSON(w, 202, map[string]any{
			"ref":     fresh.Ref,
			"status":  fresh.Status,
			"hold_id": fresh.HoldID,
			"total":   fresh.HargaJual,
			"diskon":  fresh.Diskon,
			"pesan":   "dibayar dari saldo — order jalan otomatis",
		})
		return
	}

	// Buat invoice QRIS paypan (sama dengan langgananBaru) — tanpa ini order
	// pending_payment gak pernah punya invoice_id -> webhook/reconcile gak bisa match.
	if o.HargaJual < 1000 {
		jsonErr(w, 400, "harga katalog di luar batas paypan (min 1.000)")
		return
	}
	inv, err := a.ppClient.CreateInvoice(a.store, o.HargaJual, o.Label+" "+o.Nomor)
	if err != nil {
		jsonErr(w, 502, "gagal buat invoice paypan: "+err.Error())
		return
	}
	o.InvoiceID = inv.ID
	o.ExpiresAt = inv.ExpiresAt // deadline bayar (unix) — expire lokal 5 menit
	o.Status = "pending_payment"
	o.Pesan = jadwalDetail                   // kosong kalau bukan jam rekap
	if err := a.eng.Enqueue(o); err != nil { // simpan row (status pending, worker skip)
		jsonErr(w, 500, err.Error())
		return
	}
	fresh, _ := a.store.GetOrderByRef(o.Ref)
	resp := map[string]any{
		"ref":        fresh.Ref,
		"status":     fresh.Status,
		"invoice_id": inv.ID,
		"total":      inv.Total,
		"pay_url":    inv.PayURL,
		"qr_url":     inv.QRURL,
		"expires_at": inv.ExpiresAt,
		"pesan":      "bayar QRIS total " + strconv.FormatInt(inv.Total, 10) + " — order jalan otomatis setelah paid",
	}
	if jadwalRekap {
		resp["maintenance"] = true
		resp["jadwal"] = map[string]string{
			"tanggal": jadwalInfo["tanggal"],
			"jam":     jadwalInfo["jam"],
			"wib":     jadwalInfo["wib"],
		}
		resp["pesan"] = jadwalInfo["pesan"] + " Bayar sekarang: " +
			strconv.FormatInt(inv.Total, 10) + " (QRIS)."
	}
	writeJSON(w, 202, resp)
}

func (a *API) getOrder(w http.ResponseWriter, r *http.Request) {
	id, idStr := r.PathValue("id"), r.PathValue("id")
	bolehModal := a.RequesterBolehLihatModal(r)
	if num, err := strconv.ParseInt(idStr, 10, 64); err == nil {
		o, err := a.store.GetOrder(num)
		if err != nil {
			jsonErr(w, 404, "order tidak ada")
			return
		}
		if bolehModal {
			writeJSON(w, 200, o)
		} else {
			writeJSON(w, 200, orderToView(o))
		}
		return
	}
	// bukan angka = ref (mis. f10f3762d4ae459a dari bot telegram)
	o, err := a.store.GetOrderByRef(id)
	if err != nil {
		jsonErr(w, 404, "order tidak ada")
		return
	}
	if bolehModal {
		writeJSON(w, 200, o)
	} else {
		writeJSON(w, 200, orderToView(o))
	}
}

// hapusHistory: bersihkan order history (admin). Query:
//
//	?id=<order_id>  -> hapus satu order
//	?status=failed  -> hapus semua order berstatus itu (kosong = SEMUA)
func (a *API) hapusHistory(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if id > 0 {
		if err := a.store.DeleteOrder(id); err != nil {
			jsonErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "hapus": 1})
		return
	}
	if status != "" && status != "semua" {
		n, err := a.store.DeleteOrdersByStatus(status)
		if err != nil {
			jsonErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "hapus": n})
		return
	}
	// kosong/semua -> hapus SEMUA order (tapi butuh konfirmasi=ya)
	if r.URL.Query().Get("konfirmasi") != "ya" {
		jsonErr(w, 400, "hapus SEMUA order? kirim ?konfirmasi=ya (atau pakai filter status/id)")
		return
	}
	n, err := a.store.DeleteAllOrders()
	if err != nil {
		jsonErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "hapus": n})
}

func (a *API) listOrders(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	status := r.URL.Query().Get("status")
	orders, err := a.store.ListOrders(status, limit)
	if err != nil {
		jsonErr(w, 500, err.Error())
		return
	}
	// Client (bot) cuma dapat view tanpa modal — harga modal = rafel profit.
	if a.RequesterBolehLihatModal(r) {
		writeJSON(w, 200, orders)
		return
	}
	writeJSON(w, 200, ordersToViews(orders))
}

func (a *API) status(w http.ResponseWriter, r *http.Request) {
	ok, saldo := a.eng.CekStatus()
	writeJSON(w, 200, map[string]any{
		"login":       ok,
		"saldo":       saldo,
		"wib":         db.NowWIB().Format("2006-01-02 15:04:05 WIB"),
		"maintenance": engine.IsMaintenance(db.NowWIB()),
	})
}

func (a *API) report(w http.ResponseWriter, r *http.Request) {
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	switch days {
	case 1, 7, 30:
	default:
		days = 1
	}
	lap, err := a.store.Report(days)
	if err != nil {
		jsonErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, lap)
}

func (a *API) maintenance(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{
		"maintenance": engine.IsMaintenance(db.NowWIB()),
		"pesan":       engine.MaintenanceMessage(),
	})
}

// serveFile baca dari embed FS (login.html / index.html).
func (a *API) serveFile(w http.ResponseWriter, name string) {
	b, err := fs.ReadFile(a.web, name)
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(b)
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
}

var _ = time.Now

// ---------- Watchdog order nyangkut (P1) ----------

// runningMaxUmur: order 'running' lebih lama dari ini dianggap nyangkut
// (server crash / restart di tengah jalan). Umur normal order < 2 menit.
const runningMaxUmur = 10 * time.Minute

// queuedMaxUmur: order yang nunggu worker lebih lama dari ini dianggap
// nyangkut (worker tertahan, mis. proses isipulsa lambat).
const queuedMaxUmur = 15 * time.Minute

// StartWatchdog: cek tiap menit order yang nyangkut di status 'running'.
// TIDAK di-retry (user: expire/nyangkut cukup notifikasi, bukan retry) —
// order di-fail + notifikasi admin biar tau dan bisa beli manual.
func (a *API) StartWatchdog() {
	go func() {
		for {
			time.Sleep(60 * time.Second)
			a.watchdogTick()
		}
	}()
}

func (a *API) watchdogTick() {
	// a) order yang sedang diproses tapi lama (server crash)
	stuck, err := a.store.StuckRunning(runningMaxUmur)
	if err == nil {
		for _, o := range stuck {
			a.failStuckOrder(o, "order nyangkut (server restart saat proses)")
		}
	}
	// b) order yang nunggu worker kelamaan (mis. worker tertahan krn admin
	//    buka login manual) — juga nyangkut, harus sejenis.
	queued, err := a.store.StuckQueued(queuedMaxUmur)
	if err != nil {
		return
	}
	for _, o := range queued {
		a.failStuckOrder(o, "order nunggu worker kelamaan (admin buka login manual?)")
	}
}

// failStuckOrder: order nyangkut -> failed + notif admin (TANPA retry).
func (a *API) failStuckOrder(o *db.Order, alasan string) {
	{
		// status asal bisa 'running' atau 'queued'
		from := o.Status
		ok, err := a.store.UpdateOrderStatusIf(o.ID, from, "failed",
			alasan+" — tidak diproses otomatis, cek manual", "")
		if err != nil || !ok {
			return // sudah diubah pihak lain — jangan notif dobel
		}
		log.Printf("[WATCHDOG] order #%d (ref %s) nyangkut: %s -> failed + notif", o.ID, o.Ref, alasan)
		a.TgNotify("🚨 *Order Nyangkut*\n\n" +
			"🔖 Ref: `" + o.Ref + "`\n" +
			"📱 Nomor: " + o.Nomor + "\n" +
			"📦 " + o.Label + "\n" +
			"💵 Harga: Rp " + strconv.FormatInt(o.HargaJual, 10) + "\n" +
			"⚠️ " + alasan + "\n" +
			"\nOrder TIDAK diproses ulang otomatis (biar aman).\n" +
			"Cek: kalau user sudah bayar → beli manual ke nomor tsb, atau refund.")
	}
}

// WatchdogTickForTest: paksa 1x tick watchdog (buat test).
func (a *API) WatchdogTickForTest() { a.watchdogTick() }

// notifPublicStatus: status mana yang dikirim ke channel publik.
// Default: hanya "success" (testimoni). Bisa diubah via setting
// notif_public_status (pisah koma, mis. "success,failed").
func (a *API) notifPublicStatus(status string) bool {
	raw := strings.TrimSpace(a.store.GetSetting("notif_public_status", ""))
	if raw == "" {
		// default: hanya transaksi selesai (sukses)
		return status == "success"
	}
	for _, v := range strings.Split(raw, ",") {
		if strings.TrimSpace(strings.ToLower(v)) == status {
			return true
		}
	}
	return false
}

// pushNotifPublic: bot lain push notif ke channel publik (topik testimoni).
// Body: {"pesan": "..."} — pesan disensor sebelum dikirim.
func (a *API) pushNotifPublic(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Pesan string `json:"pesan"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&req); err != nil {
		jsonErr(w, 400, "json tidak valid")
		return
	}
	req.Pesan = strings.TrimSpace(req.Pesan)
	if req.Pesan == "" {
		jsonErr(w, 400, "pesan wajib")
		return
	}
	if !a.TgNotifyPublicCustom(req.Pesan) {
		jsonErr(w, 502, "gagal kirim ke channel publik (channel belum diset atau ditolak telegram)")
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// Package api: monitor cookies isipulsa — reminder H- berapa hari (bisa diatur)
// + notif cookie invalid (max 1x per 3 hari, biar gak spam).
//
// Dua aturan:
//  1. Reminder inject ulang: cookies dianggap berlaku `cookieBerlakuHari` (30
//     hari) sejak inject terakhir — atau lebih awal kalau cookie identitas di
//     jar punya tanggal expired sendiri. Peringatan dikirim saat sisa hari <=
//     setting `cookie_ingat_hari` (default 7, 0 = reminder mati), max 1x/hari.
//     Reminder "umur >= 3 hari" yang lama DIHAPUS (terlalu awal / berisik).
//  2. Kalau cookie invalid (login gagal) — notif max 1x per 3 hari.
//
// Semua timing pakai settings DB, live tanpa restart.
package api

import (
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jhopan/agenpulsa-server/internal/db"
)

const (
	// cookieBerlakuHari: umur pakai cookie sejak inject terakhir (hari).
	// Kebijakan: inject ulang tiap 30 hari.
	cookieBerlakuHari = 30
	// cookieIngatHariDefault: default peringatan H- berapa hari sebelum batas.
	cookieIngatHariDefault = 7
	// settingCookieIngatHari: "0" = reminder mati; kosong = default 7.
	settingCookieIngatHari = "cookie_ingat_hari"
	// cookieInvalidNotifHari: jeda minimal 2 notif "cookie invalid" (hari).
	// 3 hari = 1x per 3 hari.
	cookieInvalidNotifHari = 3
	// cookieMonitorIntervalMenit: frekuensi cek cookie (menit).
	cookieMonitorIntervalMenit = 60
)

// cookieIngatHari: setting H- berapa hari sebelum batas (0 = reminder mati).
func (a *API) cookieIngatHari() int {
	raw := strings.TrimSpace(a.store.GetSetting(settingCookieIngatHari, ""))
	if raw == "" {
		return cookieIngatHariDefault
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return cookieIngatHariDefault
	}
	return n
}

// cookieBatas: kapan cookies harus di-inject ulang = inject terakhir +
// cookieBerlakuHari (30 hari), atau tanggal expired cookie identitas di jar
// kalau lebih awal (mana yang paling dekat dipakai).
func (a *API) cookieBatas() (time.Time, bool) {
	var dariJar time.Time
	if exp, _ := a.eng.CookieExpiry(); exp > 0 {
		dariJar = time.Unix(exp, 0).In(db.WIBLoc())
	}
	if raw := a.store.GetSetting("cookies_updated_at", ""); raw != "" {
		if t, err := time.ParseInLocation("2006-01-02 15:04:05", raw, db.WIBLoc()); err == nil {
			dariInject := t.AddDate(0, 0, cookieBerlakuHari)
			if dariJar.IsZero() || dariInject.Before(dariJar) {
				return dariInject, true
			}
			return dariJar, true
		}
	}
	if !dariJar.IsZero() {
		return dariJar, true
	}
	return time.Time{}, false
}

// bolehNotifReminder: 1x per hari, dan hanya kalau sisa hari <= ingat.
func bolehNotifReminder(ingatHari, sisaHari int, sudahHariIni bool) bool {
	if ingatHari <= 0 {
		return false // reminder dimatikan
	}
	if sisaHari > ingatHari {
		return false
	}
	return !sudahHariIni
}

// StartCookieMonitor loop: cek expiry cookie + status login.
// Notif expired (7 hari sebelum) + notif invalid (max 1x / 3 hari).
func (a *API) StartCookieMonitor() {
	go func() {
		time.Sleep(90 * time.Second) // biar boot selesai dulu
		for {
			a.cookieMonitorTick()
			time.Sleep(cookieMonitorIntervalMenit * time.Second)
		}
	}()
}

// cookieMonitorTick: 1 siklus monitor cookie.
func (a *API) cookieMonitorTick() {
	// --- 1. Reminder inject ulang: H-<cookie_ingat_hari> sebelum batas ---
	if ingat := a.cookieIngatHari(); ingat > 0 {
		if batas, ok := a.cookieBatas(); ok {
			sisaHari := int(math.Ceil(time.Until(batas).Hours() / 24))
			hariIni := db.NowWIB().Format("2006-01-02")
			sudah := a.store.GetSetting("cookie_notif_sent", "") == hariIni
			if bolehNotifReminder(ingat, sisaHari, sudah) {
				_ = a.store.SetSetting("cookie_notif_sent", hariIni)
				batasWIB := batas.Format("2006-01-02 15:04")
				var pesan string
				if sisaHari <= 0 {
					pesan = "🍪 *Cookies isipulsa sudah lewat batas*\n\n" +
						"Batas pakai: " + batasWIB + " WIB (kebijakan 30 hari sejak inject terakhir).\n\n" +
						"Inject cookies baru SEKARANG di web admin → Akun Login (export Cookie-Editor), " +
						"biar order gak gagal mendadak."
				} else {
					pesan = fmt.Sprintf("🍪 *Reminder Cookies*\n\n"+
						"Sisa *%d hari* lagi sebelum cookies isipulsa sebaiknya diganti.\n"+
						"Batas pakai: %s WIB (kebijakan %d hari sejak inject terakhir).\n\n"+
						"Inject cookies baru di web admin → Akun Login (export Cookie-Editor).\n"+
						"_(Ingatkan H-%d hari, bisa diubah di Pengaturan)_",
						sisaHari, batasWIB, cookieBerlakuHari, ingat)
				}
				log.Printf("[COOKIE REMINDER] sisa %d hari (batas %s)", sisaHari, batasWIB)
				a.TgNotify(pesan)
			}
		}
	}

	// --- 2. Cookie invalid / login gagal (max 1x per 3 hari) ---
	// Selalu dicek — walaupun cookies masih dalam masa pakai.
	login, _, pesan, err := a.eng.IsipCekStatusDetail()
	if err != nil {
		// Cek gagal (SSL reset/timeout/helper crash) BUKAN bukti cookie mati.
		log.Printf("[COOKIE] cek status gagal sementara (bukan cookie): %v", err)
		return
	}
	if login {
		// login normal — reset flag biar notif invalid lagi bisa terkirim
		_ = a.store.SetSetting("cookie_invalid_notif_at", "")
		return
	}
	alasan := "login isipulsa gagal — cookie tidak valid / sesi habis"
	if pesan != "" {
		alasan += ": " + pesan
	}
	a.kirimCookieInvalid(alasan)
}

// bolehNotifInvalid: true kalau boleh kirim notif "cookie invalid".
// Aturan: max 1x per cookieInvalidNotifHari (3 hari).
// lastNotif = setting "cookie_invalid_notif_at" (format WIB), "" = belum pernah.
func bolehNotifInvalid(lastNotif string, now time.Time) bool {
	if lastNotif == "" {
		return true
	}
	t, err := time.ParseInLocation("2006-01-02 15:04:05", lastNotif, db.WIBLoc())
	if err != nil {
		return true // format rusak -> boleh (mending spam daripada diam)
	}
	return now.Sub(t) >= cookieInvalidNotifHari*24*time.Hour
}

// kirimCookieInvalid: notif cookie invalid, max 1x per 3 hari.
func (a *API) kirimCookieInvalid(alasan string) {
	last := a.store.GetSetting("cookie_invalid_notif_at", "")
	if !bolehNotifInvalid(last, db.NowWIB()) {
		return // masih dalam 3 hari — jangan spam
	}
	_ = a.store.SetSetting("cookie_invalid_notif_at", db.NowWIB().Format("2006-01-02 15:04:05"))
	log.Printf("[COOKIE INVALID] %s", alasan)
	a.TgNotify("⚠️ *Cookies isipulsa bermasalah*\n\n" +
		"Alasan: " + alasan + "\n\n" +
		"Sesi login isipulsa gak bisa dipakai — order bakal GAGAL.\n" +
		"Segera inject cookies baru di web admin → Akun Login.\n" +
		"(Notifikasi ini max 1x per " + strconv.Itoa(cookieInvalidNotifHari) + " hari.)")
}

// CookieStatusExtra: info tambahan cookie buat web admin + bot poll.
type CookieStatusExtra struct {
	BatasUnix    int64  `json:"expire_unix"` // batas pakai (tetap nama lama utk UI)
	BatasWIB     string `json:"expire_wib"`
	SisaHari     int    `json:"sisa_hari"`
	JumlahCookie int    `json:"jumlah_cookie"`
	IngatHari    int    `json:"ingat_hari"`
	UpdatedAt    string `json:"cookies_updated_at,omitempty"`
	InvalidSince string `json:"invalid_notif_at,omitempty"`
}

// cookieStatusExtra: kumpulkan info batas pakai cookie + pengingat.
func (a *API) cookieStatusExtra() CookieStatusExtra {
	out := CookieStatusExtra{}
	if _, n := a.eng.CookieExpiry(); n > 0 {
		out.JumlahCookie = n
	}
	if batas, ok := a.cookieBatas(); ok {
		out.BatasUnix = batas.Unix()
		out.BatasWIB = batas.Format("2006-01-02 15:04")
		out.SisaHari = int(math.Ceil(time.Until(batas).Hours() / 24))
	}
	out.IngatHari = a.cookieIngatHari()
	out.UpdatedAt = a.store.GetSetting("cookies_updated_at", "")
	out.InvalidSince = a.store.GetSetting("cookie_invalid_notif_at", "")
	return out
}

// cookiePesan: pesan status cookie (dipakai bot poll / web).
func (a *API) cookiePesan(umur float64) string {
	extra := a.cookieStatusExtra()
	if extra.BatasUnix == 0 {
		return cookiePesanLama(umur)
	}
	ingat := extra.IngatHari
	switch {
	case extra.SisaHari <= 0:
		return "⚠️ Cookies isipulsa sudah lewat batas pakai (" + extra.BatasWIB + " WIB). Inject cookies baru sekarang di web admin → Akun Login."
	case ingat > 0 && extra.SisaHari <= ingat:
		return fmt.Sprintf("⏳ Reminder: sisa %d hari lagi sebelum cookies isipulsa sebaiknya diganti (batas %s WIB).",
			extra.SisaHari, extra.BatasWIB)
	default:
		return fmt.Sprintf("Cookies isipulsa aktif. Batas pakai %s WIB (sisa %d hari).",
			extra.BatasWIB, extra.SisaHari)
	}
}

// cookiePesanLama: fallback kalau batas pakai belum bisa dihitung (belum inject).
func cookiePesanLama(umur float64) string {
	if umur < 0 {
		return "Belum ada cookies tercatat — inject cookies di web admin -> Akun Login."
	}
	return fmt.Sprintf("Cookies isipulsa umur %d hari (batas pakai belum tercatat).", int(umur/24))
}

// Export guard untuk test (bukan bagian API publik).
func BolehNotifInvalidForTest(lastNotif string, now time.Time) bool {
	return bolehNotifInvalid(lastNotif, now)
}

// BolehNotifReminderForTest: true kalau boleh kirim reminder inject ulang.
func BolehNotifReminderForTest(ingatHari, sisaHari int, sudahNotifHariIni bool) bool {
	return bolehNotifReminder(ingatHari, sisaHari, sudahNotifHariIni)
}

// CookieIngatDefaultForTest: default H- hari (7) — dipakai test lintas paket.
func CookieIngatDefaultForTest() int { return cookieIngatHariDefault }

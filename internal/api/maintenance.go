// Package api: penjadwalan otomatis saat jam rekap isipulsa (23:40-00:35 WIB).
//
// Order manual yang masuk mendekati/di dalam window rekap TIDAK ditolak dan
// TIDAK dibiarkan dibatalkan worker setelah dibayar: order itu otomatis
// dijadwalkan ke 00:37 WIB (2 menit setelah rekap) dan user dikasih info.
package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jhopan/agenpulsa-server/internal/db"
	"github.com/jhopan/agenpulsa-server/internal/engine"
)

// apiNow: jam sekarang untuk keputusan jadwal rekap. Bisa diganti di test
// (SetNowForTest) supaya bisa menguji window 23:40-00:35 tanpa menunggu jam itu.
var apiNow = db.NowWIB

// SetNowForTest: override jam sekarang untuk test; nil = balik ke jam normal.
func SetNowForTest(fn func() time.Time) {
	if fn == nil {
		apiNow = db.NowWIB
		return
	}
	apiNow = fn
}

// rekapBufferMenit: order manual yang masuk N menit SEBELUM window rekap sudah
// dianggap kena rekap (antrean + pembayaran QRIS 5 menit bisa nyangkut masuk
// window) -> langsung dijadwalkan. 10 = mulai 23:30 WIB.
const rekapBufferMenit = 10

// pakaiJadwalRekap: order manual di jam ini harus dijadwalkan (window rekap
// atau <= rekapBufferMenit sebelum window).
func pakaiJadwalRekap(now time.Time) bool {
	return engine.IsMaintenanceBuffer(now, rekapBufferMenit)
}

// jadwalRekapDetail: detail jadwal (format yang diparse langgananAktifkan)
// + info jadwal untuk response/notif.
func jadwalRekapDetail(now time.Time) (detail string, info map[string]string) {
	tanggal, jam, t := jadwalSetelahMaintenance(now)
	b, _ := json.Marshal(map[string]string{
		"tipe":          "sekali",
		"jam":           tanggal + " " + jam,
		"interval_hari": "0",
	})
	wib := t.Format("02/01/2006 15:04") + " WIB"
	return "jadwal: " + string(b), map[string]string{
		"tanggal": tanggal,
		"jam":     jam,
		"wib":     wib,
		"pesan": fmt.Sprintf(
			"Jam rekap isipulsa 23:40-00:35 WIB — order ini otomatis DIJADWALKAN. "+
				"Pengisian paket dilakukan %s (setelah rekap).", wib),
	}
}

// jadwalSetelahMaintenance: tanggal (DD/MM/YYYY) + jam (HH:MM) WIB 00:37 —
// dua menit setelah window rekap tutup. Kalau 00:37 hari ini sudah lewat,
// pakai besok.
func jadwalSetelahMaintenance(now time.Time) (tanggal, jam string, t time.Time) {
	wib := now.In(db.WIBLoc())
	t = time.Date(wib.Year(), wib.Month(), wib.Day(), 0, 37, 0, 0, db.WIBLoc())
	if !t.After(wib) {
		t = t.AddDate(0, 0, 1)
	}
	return t.Format("02/01/2006"), t.Format("15:04"), t
}

// saranJadwalResponse: untuk jalur yang TIDAK bisa dijadwalkan otomatis
// (bayar saldo: hold tidak boleh menginap semalaman) -> 409 + saran jadwal.
func saranJadwalResponse(w http.ResponseWriter, now time.Time, alasan string) {
	_, info := jadwalRekapDetail(now)
	writeJSON(w, http.StatusConflict, map[string]any{
		"error":       alasan + " Gunakan pembelian BERJADWAL pada " + info["wib"] + ".",
		"maintenance": true,
		"saran_jadwal": map[string]string{
			"tanggal": info["tanggal"],
			"jam":     info["jam"],
			"wib":     info["wib"],
		},
	})
}

// jadwalkanOrderRekap: order TANPA pembayaran (api/admin) saat rekap -> simpan
// sebagai 'scheduled' + buat jadwal 00:37, tanpa masuk queue (worker akan
// membatalkannya kalau diantre).
func (a *API) jadwalkanOrderRekap(w http.ResponseWriter, o *db.Order) {
	now := apiNow()
	var info map[string]string
	o.Pesan, info = jadwalRekapDetail(now)
	o.Status = "scheduled"
	id, err := a.store.CreateOrder(o)
	if err != nil {
		jsonErr(w, 500, err.Error())
		return
	}
	o.ID = id
	if err := a.langgananAktifkan(o); err != nil {
		_ = a.store.UpdateOrderStatus(o.ID, "failed", "gagal buat jadwal rekap: "+err.Error(), "")
		jsonErr(w, 500, "gagal buat jadwal: "+err.Error())
		return
	}
	writeJSON(w, 202, map[string]any{
		"ref":         o.Ref,
		"status":      "scheduled",
		"maintenance": true,
		"jadwal": map[string]string{
			"tanggal": info["tanggal"],
			"jam":     info["jam"],
			"wib":     info["wib"],
		},
		"pesan": info["pesan"],
	})
}

// hasJadwalDetail: order pending punya detail jadwal (langganan atau otomatis
// saat rekap) -> setelah dibayar dibuat jadwal, bukan diantre.
func hasJadwalDetail(pesan string) bool {
	return strings.Contains(pesan, "jadwal: ")
}

// jamDiMaintenance: "HH:MM" atau "DD/MM/YYYY HH:MM" jatuh di window rekap.
// Hanya jam-menit yang dicek (IsMaintenance memang window harian).
func jamDiMaintenance(jam string) bool {
	f := strings.Fields(jam)
	if len(f) == 0 {
		return false
	}
	t, err := time.ParseInLocation("15:04", f[len(f)-1], db.WIBLoc())
	if err != nil {
		return false
	}
	return engine.IsMaintenance(t)
}

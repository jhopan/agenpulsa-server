package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jhopan/agenpulsa-server/internal/db"
)

func wib(y int, mo time.Month, d, h, mi int) time.Time {
	return time.Date(y, mo, d, h, mi, 0, 0, db.WIBLoc())
}

// TestJadwalSetelahMaintenance: saran jadwal = 00:37 WIB (2 menit setelah
// rekap tutup 00:35), hari ini kalau belum lewat, besok kalau sudah lewat.
func TestJadwalSetelahMaintenance(t *testing.T) {
	cases := []struct {
		now          time.Time
		tanggal, jam string
	}{
		{wib(2026, 12, 5, 23, 30), "06/12/2026", "00:37"}, // buffer 23:30 -> rekap malam itu, 00:37 besoknya
		{wib(2026, 12, 5, 23, 45), "06/12/2026", "00:37"},
		{wib(2026, 12, 6, 0, 10), "06/12/2026", "00:37"},  // masih di window, 00:37 hari itu
		{wib(2026, 12, 4, 23, 45), "05/12/2026", "00:37"}, // mulai rekap malam
		{wib(2026, 12, 5, 0, 10), "05/12/2026", "00:37"},  // masih di window
		{wib(2026, 12, 5, 0, 34), "05/12/2026", "00:37"},  // 1 menit sebelum tutup
		{wib(2026, 12, 5, 0, 36), "05/12/2026", "00:37"},  // 00:37 hari ini masih depan
		{wib(2026, 12, 5, 0, 38), "06/12/2026", "00:37"},  // 00:37 hari ini lewat
		{wib(2026, 12, 5, 12, 0), "06/12/2026", "00:37"},  // siang: saran besok
	}
	for _, c := range cases {
		tgl, jam, _ := jadwalSetelahMaintenance(c.now)
		if tgl != c.tanggal || jam != c.jam {
			t.Errorf("%s: dapat %s %s, mau %s %s", c.now, tgl, jam, c.tanggal, c.jam)
		}
	}
}

// TestPakaiJadwalRekap: window rekap 23:40-00:35 + buffer 10 menit (23:30)
// sebelum window -> order manual dijadwalkan otomatis.
func TestPakaiJadwalRekap(t *testing.T) {
	cases := []struct {
		now time.Time
		mau bool
	}{
		{wib(2026, 12, 4, 12, 0), false},
		{wib(2026, 12, 4, 23, 29), false},
		{wib(2026, 12, 4, 23, 30), true}, // buffer 10 menit (contoh user)
		{wib(2026, 12, 4, 23, 39), true},
		{wib(2026, 12, 4, 23, 40), true}, // window mulai
		{wib(2026, 12, 5, 0, 0), true},
		{wib(2026, 12, 5, 0, 34), true},
		{wib(2026, 12, 5, 0, 35), false}, // window tutup
		{wib(2026, 12, 5, 6, 0), false},
	}
	for _, c := range cases {
		if got := pakaiJadwalRekap(c.now); got != c.mau {
			t.Errorf("pakaiJadwalRekap(%s) = %v, mau %v", c.now, got, c.mau)
		}
	}
}

// TestJadwalRekapDetail: detail jadwal (dibaca langgananAktifkan) + info 00:37.
func TestJadwalRekapDetail(t *testing.T) {
	detail, info := jadwalRekapDetail(wib(2026, 12, 4, 23, 30))
	if !hasJadwalDetail(detail) {
		t.Fatalf("detail harus punya marker jadwal: %q", detail)
	}
	if info["tanggal"] != "05/12/2026" || info["jam"] != "00:37" {
		t.Errorf("info jadwal salah: %+v", info)
	}
	var isi map[string]string
	i := strings.Index(detail, "jadwal: ")
	if err := json.Unmarshal([]byte(detail[i+8:]), &isi); err != nil {
		t.Fatalf("detail bukan JSON valid: %v (%q)", err, detail)
	}
	if isi["tipe"] != "sekali" || isi["jam"] != "05/12/2026 00:37" {
		t.Errorf("isi detail salah: %+v", isi)
	}
	if !strings.Contains(info["pesan"], "00:37 WIB") {
		t.Errorf("pesan info harus sebut jam 00:37: %q", info["pesan"])
	}

	if hasJadwalDetail("pembayaran diterima (paypan)") {
		t.Error("pesan biasa tidak boleh dianggap punya jadwal")
	}
}

// TestSaranJadwalResponse: jalur yang tak bisa dijadwalkan otomatis (bayar
// saldo) -> 409 + saran_jadwal untuk tombol shortcut bot.
func TestSaranJadwalResponse(t *testing.T) {
	rec := httptest.NewRecorder()
	saranJadwalResponse(rec, wib(2026, 12, 4, 23, 45), "Pembayaran saldo tidak bisa dijadwalkan.")
	if rec.Code != 409 {
		t.Errorf("status = %d, mau 409", rec.Code)
	}
	var body struct {
		Error       string            `json:"error"`
		Maintenance bool              `json:"maintenance"`
		Saran       map[string]string `json:"saran_jadwal"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.Maintenance || body.Error == "" {
		t.Errorf("body kurang: %+v", body)
	}
	if body.Saran["tanggal"] != "05/12/2026" || body.Saran["jam"] != "00:37" {
		t.Errorf("saran jadwal salah: %+v", body.Saran)
	}
}

// TestJamDiMaintenance: batas window 23:40:00 - 00:34:59 WIB.
func TestJamDiMaintenance(t *testing.T) {
	cases := map[string]bool{
		"23:39":            false,
		"23:40":            true,
		"23:59":            true,
		"00:00":            true,
		"00:34":            true,
		"00:35":            false, // tutup
		"00:37":            false, // saran jadwal
		"12:00":            false,
		"07/12/2026 23:45": true,
		"07/12/2026 00:37": false,
	}
	for jam, mau := range cases {
		if got := jamDiMaintenance(jam); got != mau {
			t.Errorf("jamDiMaintenance(%q) = %v, mau %v", jam, got, mau)
		}
	}
}

// TestValidJadwalTolakMaintenance: jadwal (harian/interval/sekali) tidak boleh
// jatuh di window rekap — server-side, bukan cuma di bot.
func TestValidJadwalTolakMaintenance(t *testing.T) {
	base := jadwalReq{Label: "x", CatalogID: 1, Nomor: "081234567890"}

	req := base
	req.Tipe, req.Jam = "harian", "23:50"
	if err := validJadwal(&req); err == nil {
		t.Error("harian 23:50 harus ditolak")
	}

	req = base
	req.Tipe, req.Jam = "harian", "12:00"
	if err := validJadwal(&req); err != nil {
		t.Errorf("harian 12:00 harus lolos: %v", err)
	}

	req = base
	req.Tipe, req.Jam = "sekali", "07/12/2026 00:10"
	if err := validJadwal(&req); err == nil {
		t.Error("sekali 00:10 harus ditolak (window rekap)")
	}

	req = base
	req.Tipe, req.Jam = "sekali", "07/12/2026 00:37"
	if err := validJadwal(&req); err != nil {
		t.Errorf("sekali 00:37 harus lolos: %v", err)
	}
}

// TestGuardPakaiWIBBukanTZServer: server produksi jalan di WITA (UTC+8) —
// semua keputusan rekap harus tetap pakai WIB (UTC+7), bukan zona server.
func TestGuardPakaiWIBBukanTZServer(t *testing.T) {
	if _, off := time.Now().In(db.WIBLoc()).Zone(); off != 7*3600 {
		t.Fatalf("WIBLoc offset = %d detik, mau 25200 (+7)", off)
	}
	wita := time.FixedZone("WITA", 8*3600)

	// 05/12/2026 00:40 WITA = 04/12/2026 23:40 WIB -> window rekap mulai.
	if !pakaiJadwalRekap(time.Date(2026, 12, 5, 0, 40, 0, 0, wita)) {
		t.Error("00:40 WITA (=23:40 WIB) harus masuk rekap")
	}
	// 05/12/2026 01:35 WITA = 05/12/2026 00:35 WIB -> window tutup.
	if pakaiJadwalRekap(time.Date(2026, 12, 5, 1, 35, 0, 0, wita)) {
		t.Error("01:35 WITA (=00:35 WIB) sudah di luar rekap")
	}
	// 05/12/2026 00:30 WITA = 04/12/2026 23:30 WIB -> buffer, jadwal 05/12 00:37 WIB.
	tgl, jam, tm := jadwalSetelahMaintenance(time.Date(2026, 12, 5, 0, 30, 0, 0, wita))
	if tgl != "05/12/2026" || jam != "00:37" {
		t.Errorf("23:30 WIB (00:30 WITA): dapat %s %s, mau 05/12/2026 00:37", tgl, jam)
	}
	if h, m := tm.In(db.WIBLoc()).Hour(), tm.In(db.WIBLoc()).Minute(); h != 0 || m != 37 {
		t.Errorf("jam hasil dalam WIB = %02d:%02d, mau 00:37", h, m)
	}
}

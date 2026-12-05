package api

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/jhopan/agenpulsa-server/internal/db"
	"github.com/jhopan/agenpulsa-server/internal/engine"
)

func newCookieAPI(t *testing.T) *API {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return &API{store: store}
}

// Reminder H- berapa hari bisa diatur; 0 = mati; nilai ngawur = default.
func TestCookieIngatHariSetting(t *testing.T) {
	a := newCookieAPI(t)
	if got := a.cookieIngatHari(); got != cookieIngatHariDefault {
		t.Errorf("default = %d, ingin %d", got, cookieIngatHariDefault)
	}
	_ = a.store.SetSetting(settingCookieIngatHari, "14")
	if got := a.cookieIngatHari(); got != 14 {
		t.Errorf("setting 14 -> %d", got)
	}
	_ = a.store.SetSetting(settingCookieIngatHari, "0")
	if got := a.cookieIngatHari(); got != 0 {
		t.Errorf("setting 0 (mati) -> %d", got)
	}
	if bolehNotifReminder(0, 1, false) {
		t.Error("ingat 0 tidak boleh notif")
	}
	_ = a.store.SetSetting(settingCookieIngatHari, "ngawur")
	if got := a.cookieIngatHari(); got != cookieIngatHariDefault {
		t.Errorf("nilai ngawur -> %d, ingin default %d", got, cookieIngatHariDefault)
	}
}

// Batas pakai = inject terakhir + 30 hari (kalau jar tidak punya tanggal lebih awal),
// dan reminder menyala saat sisa <= ingat_hari.
func TestCookieBatasDariInject(t *testing.T) {
	a := newCookieAPI(t)
	t.Setenv("AP_COOKIES", filepath.Join(t.TempDir(), "cookies.json")) // jar kosong
	eng, err := engine.New(a.store)
	if err != nil {
		t.Fatal(err)
	}
	a.eng = eng

	if _, ok := a.cookieBatas(); ok {
		t.Fatal("belum ada inject -> batas belum diketahui")
	}

	// inject 23 hari lalu -> sisa 7 hari
	inject := db.NowWIB().AddDate(0, 0, -23).Format("2006-01-02 15:04:05")
	_ = a.store.SetSetting("cookies_updated_at", inject)
	batas, ok := a.cookieBatas()
	if !ok {
		t.Fatal("batas harus terhitung dari cookies_updated_at")
	}
	sisa := int(math.Ceil(time.Until(batas).Hours() / 24))
	if sisa != 7 {
		t.Errorf("sisa hari = %d, ingin 7", sisa)
	}
	if !bolehNotifReminder(7, sisa, false) {
		t.Error("sisa 7 dengan ingat 7 -> harus notif")
	}
	if bolehNotifReminder(3, sisa, false) {
		t.Error("sisa 7 dengan ingat 3 -> belum waktunya")
	}
	if !bolehNotifReminder(14, sisa, false) {
		t.Error("sisa 7 dengan ingat 14 -> harus notif")
	}

	// extra status ikut memakai batas yang sama
	extra := a.cookieStatusExtra()
	if extra.BatasUnix == 0 || extra.IngatHari != cookieIngatHariDefault || extra.SisaHari != 7 {
		t.Errorf("status extra salah: %+v", extra)
	}
}

package api

import (
	"os"
	"strings"
	"testing"

	"github.com/jhopan/agenpulsa-server/internal/db"
)

// client_id AgenPulsa harus dipetakan ke provider + external_id PanWallet.
func TestPanwalletIdentitas(t *testing.T) {
	cases := []struct {
		clientID string
		provider string
		external string
		ok       bool
	}{
		{"tg:1491946180", "telegram", "1491946180", true},
		{"tg: 123 ", "telegram", "123", true},
		{"wa:628123456789", "whatsapp", "628123456789", true},
		{"wa:628123456789@s.whatsapp.net", "whatsapp", "628123456789", true},
		{"wa:08123456789", "whatsapp", "628123456789", true}, // 0 -> 62
		{"tg:", "", "", false},
		{"wa:", "", "", false},
		{"admin:KEY-ADMIN", "", "", false},
		{"anon", "", "", false},
		{"", "", "", false},
	}

	for _, c := range cases {
		provider, external, ok := panwalletIdentitas(c.clientID)
		if ok != c.ok || provider != c.provider || external != c.external {
			t.Errorf("panwalletIdentitas(%q) = (%q, %q, %v), ingin (%q, %q, %v)",
				c.clientID, provider, external, ok, c.provider, c.external, c.ok)
		}
	}
}

// Diskon bayar saldo TIDAK boleh membuat harga menyentuh modal.
//
// Kalau margin lebih kecil dari setelan diskon, potongannya yang dikurangi —
// bukan harganya yang diturunkan sampai rugi.
func TestHitungDiskonTidakSampaiBawahModal(t *testing.T) {
	cases := []struct {
		nama    string
		jual    int64
		modal   int64
		setting int64
		want    int64
	}{
		{"margin cukup -> diskon penuh", 17000, 13749, 1000, 1000},
		{"margin mepet -> dipotong", 9400, 8900, 1000, 499},
		{"margin habis -> tanpa diskon", 9400, 9400, 1000, 0},
		{"modal di atas harga -> tanpa diskon", 9400, 9500, 1000, 0},
		{"setelan 0 -> diskon mati", 17000, 13749, 0, 0},
		{"setelan negatif -> diskon mati", 17000, 13749, -500, 0},
		{"harga nol -> tanpa diskon", 0, 0, 1000, 0},
	}

	for _, c := range cases {
		if got := hitungDiskon(c.jual, c.modal, c.setting); got != c.want {
			t.Errorf("%s: hitungDiskon(jual=%d, modal=%d, setting=%d) = %d, ingin %d",
				c.nama, c.jual, c.modal, c.setting, got, c.want)
		}
	}
}

// PanwalletError membedakan penolakan permanen (4xx) dari sementara (5xx).
func TestPanwalletErrorPermanen(t *testing.T) {
	if !(&PanwalletError{Status: 409, Message: "hold sudah diproses"}).Permanen() {
		t.Error("409 harus dianggap permanen")
	}
	if !(&PanwalletError{Status: 404, Message: "hold tidak ditemukan"}).Permanen() {
		t.Error("404 harus dianggap permanen")
	}
	if (&PanwalletError{Status: 503, Message: "database belum siap"}).Permanen() {
		t.Error("503 harus dianggap sementara (boleh dicoba lagi)")
	}
}

// Top-up HANYA lewat bot Telegram PanWallet: link + pesan harus konsisten di
// semua jalur (setting DB -> env -> default).
func TestPesanTopupArahkanKeBotPanwallet(t *testing.T) {
	store, err := db.Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	a := &API{store: store}

	// default: panwalletbot
	if got := a.panwalletBotUsername(); got != "panwalletbot" {
		t.Errorf("default username = %q, ingin panwalletbot", got)
	}
	if got := a.panwalletBotURL(); got != "https://t.me/panwalletbot" {
		t.Errorf("default url = %q", got)
	}

	// setting DB menang, dan "@" dibersihkan
	_ = store.SetSetting(settingPanwalletBot, "@BotSaldoKita")
	if got := a.panwalletBotUsername(); got != "BotSaldoKita" {
		t.Errorf("username dari setting = %q", got)
	}
	if got := a.panwalletBotURL(); got != "https://t.me/BotSaldoKita" {
		t.Errorf("url dari setting = %q", got)
	}

	// pesan menyebut link + minimal top-up + saldo tidak bisa diuangkan
	pesan := a.pesanTopup(15000)
	for _, wajib := range []string{"https://t.me/BotSaldoKita", "@BotSaldoKita", "15000", "25000", "tidak bisa diuangkan"} {
		if !strings.Contains(pesan, wajib) {
			t.Errorf("pesan topup tidak memuat %q: %s", wajib, pesan)
		}
	}
	if strings.Contains(a.pesanTopup(0), "kurang") {
		t.Error("pesan tanpa kekurangan tidak boleh menyebut kurang")
	}
}

// Env PANWALLET_BOT jadi fallback kalau setting DB kosong.
func TestPanwalletBotFallbackEnv(t *testing.T) {
	store, err := db.Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	a := &API{store: store}

	t.Setenv("PANWALLET_BOT", "bot-dari-env")
	if got := a.panwalletBotUsername(); got != "bot-dari-env" {
		t.Errorf("username dari env = %q", got)
	}
	t.Setenv("PANWALLET_BOT", "")
	if got := a.panwalletBotUsername(); got != panwalletBotDefault {
		t.Errorf("tanpa env/setting = %q, ingin %q", got, panwalletBotDefault)
	}
	_ = os.Unsetenv("PANWALLET_BOT")
}

// SaldoKurangError membawa angka (butuh/tersedia) supaya handler bisa kirim
// kekurangan + tombol top-up ke bot.
func TestSaldoKurangErrorMembawaAngka(t *testing.T) {
	err := &SaldoKurangError{Butuh: 25000, Tersedia: 5000}
	want := "saldo tidak cukup (butuh Rp 25000, tersedia Rp 5000)"
	if err.Error() != want {
		t.Errorf("Error() = %q, ingin %q", err.Error(), want)
	}
}

// Diskon per item katalog menang atas setting global (0 = pakai global).
func TestDiskonOverridePerItem(t *testing.T) {
	store, err := db.Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	a := &API{store: store}
	_ = store.SetSetting(settingDiskonSaldo, "500")

	global := &db.CatalogItem{HargaJual: 6500, HargaMax: 4550} // margin 1950
	if got := a.diskonUntukItem(global); got != 500 {
		t.Errorf("diskon global = %d, ingin 500", got)
	}

	lebih := &db.CatalogItem{HargaJual: 6500, HargaMax: 4550, DiskonSaldo: 1200}
	if got := a.diskonUntukItem(lebih); got != 1200 {
		t.Errorf("override item = %d, ingin 1200", got)
	}

	// override tetap dibatasi margin (tidak menyentuh modal)
	mepet := &db.CatalogItem{HargaJual: 6500, HargaMax: 6400, DiskonSaldo: 1200}
	if got := a.diskonUntukItem(mepet); got != 99 {
		t.Errorf("override mepet = %d, ingin 99 (margin 100 - 1)", got)
	}

	if got := a.diskonUntukItem(nil); got != 0 {
		t.Errorf("item nil = %d, ingin 0", got)
	}
}

// Toggle pembayaran saldo: default aktif, "0" = nonaktif.
func TestPanwalletAktifToggle(t *testing.T) {
	store, err := db.Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	a := &API{store: store}

	if !a.panwalletAktif() {
		t.Error("default harus aktif")
	}
	_ = store.SetSetting(settingPanwalletAktif, "0")
	if a.panwalletAktif() {
		t.Error("setting 0 harus nonaktif")
	}
	_ = store.SetSetting(settingPanwalletAktif, "1")
	if !a.panwalletAktif() {
		t.Error("setting 1 harus aktif")
	}
}

// Minimal top-up bisa diatur dari panel; invalid/kosong = default 25.000.
func TestMinTopupSetting(t *testing.T) {
	store, err := db.Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	a := &API{store: store}

	if got := a.minTopup(); got != minTopupPanwallet {
		t.Errorf("default = %d, ingin %d", got, minTopupPanwallet)
	}
	_ = store.SetSetting(settingPanwalletMinTopup, "50000")
	if got := a.minTopup(); got != 50000 {
		t.Errorf("setting = %d, ingin 50000", got)
	}
	_ = store.SetSetting(settingPanwalletMinTopup, "abc")
	if got := a.minTopup(); got != minTopupPanwallet {
		t.Errorf("invalid = %d, ingin default %d", got, minTopupPanwallet)
	}
}

package api

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jhopan/agenpulsa-server/internal/db"
)

// settingDiskonSaldo = potongan harga (rupiah) kalau pelanggan bayar pakai saldo.
// 0 = diskon mati (saldo tetap bisa dipakai, tanpa potongan).
const settingDiskonSaldo = "diskon_saldo"

// settingPanwalletBot = username bot Telegram PanWallet (registrasi + top-up).
// Bot toko TIDAK pernah bikin top-up sendiri: semua arah top-up ke bot ini.
const settingPanwalletBot = "panwallet_bot"

// settingPanwalletAktif = "1"/"0" — matikan pembayaran saldo tanpa menghapus config.
const settingPanwalletAktif = "panwallet_aktif"

// settingPanwalletMinTopup = batas minimal top-up untuk info ke pelanggan
// (aturan tetap di PanWallet; ini supaya pesan & panel bisa disesuaikan).
const settingPanwalletMinTopup = "panwallet_min_topup"

// panwalletBotDefault dipakai kalau setting & env kosong.
const panwalletBotDefault = "panwalletbot"

// minTopupPanwallet batas minimal top-up (aturan PanWallet) — dikirim ke klien
// biar bot bisa mengingatkan sebelum pelanggan mencoba nominal kekecilan.
const minTopupPanwallet = 25000

// panwalletBotUsername: setting DB -> env PANWALLET_BOT -> default.
func (a *API) panwalletBotUsername() string {
	user := strings.TrimSpace(a.store.GetSetting(settingPanwalletBot, ""))
	if user == "" {
		user = strings.TrimSpace(os.Getenv("PANWALLET_BOT"))
	}
	if user == "" {
		user = panwalletBotDefault
	}
	return strings.TrimPrefix(user, "@")
}

// panwalletAktif: pembayaran saldo aktif? (default aktif kalau setting kosong)
func (a *API) panwalletAktif() bool {
	v := strings.ToLower(strings.TrimSpace(a.store.GetSetting(settingPanwalletAktif, "")))
	switch v {
	case "0", "false", "off", "no":
		return false
	}
	return true
}

// minTopup: batas minimal top-up untuk info ke pelanggan (default 25.000).
func (a *API) minTopup() int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(a.store.GetSetting(settingPanwalletMinTopup, "")), 10, 64)
	if err != nil || n <= 0 {
		return minTopupPanwallet
	}
	return n
}

// diskonUntukItem: override diskon per item katalog menang atas setting global.
func (a *API) diskonUntukItem(it *db.CatalogItem) int64 {
	if it == nil {
		return 0
	}
	setting := a.diskonSaldo()
	if it.DiskonSaldo > 0 {
		setting = it.DiskonSaldo
	}
	return hitungDiskon(it.HargaJual, it.HargaMax, setting)
}

// panwalletBotURL tautan bot saldo (satu-satunya tempat top-up).
func (a *API) panwalletBotURL() string {
	return "https://t.me/" + a.panwalletBotUsername()
}

// pesanTopup arahan top-up. Dipakai semua jalur: saldo kurang, /topup di bot,
// atau saat pelanggan minta info saldo.
func (a *API) pesanTopup(kurang int64) string {
	pesan := "Top up saldo lewat bot PanWallet: @" + a.panwalletBotUsername() +
		" (" + a.panwalletBotURL() + ")."
	if kurang > 0 {
		pesan = fmt.Sprintf("Saldo kurang Rp %d. ", kurang) + pesan
	}
	return pesan + fmt.Sprintf(" Minimal top up Rp %d. Saldo tidak bisa diuangkan.", a.minTopup())
}

// SaldoKurangError: saldo tidak cukup untuk bayar order ini.
//
// Dipisah dari error biasa supaya handler bisa mengirim angka + tautan top-up
// ke bot (bukan cuma teks pesan).
type SaldoKurangError struct {
	Butuh    int64
	Tersedia int64
}

func (e *SaldoKurangError) Error() string {
	return fmt.Sprintf("saldo tidak cukup (butuh Rp %d, tersedia Rp %d)", e.Butuh, e.Tersedia)
}

// saldoHoldTTL = masa berlaku hold.
//
// Bayar saldo tidak punya deadline bayar (saldonya dikunci saat order dibuat),
// jadi ini batas aman kalau order nyangkut: lewat TTL, PanWallet otomatis
// mengembalikan saldo pelanggan.
const saldoHoldTTL = 30 * time.Minute

// panwalletIdentitas memetakan client_id AgenPulsa ke provider PanWallet.
//
// client_id AgenPulsa: "tg:<chat_id>" / "wa:<jid>". Selain itu (mis.
// "admin:<key>", "anon") tidak punya padanan.
func panwalletIdentitas(clientID string) (provider, externalID string, ok bool) {
	clientID = strings.TrimSpace(clientID)
	switch {
	case strings.HasPrefix(clientID, "tg:"):
		id := strings.TrimSpace(strings.TrimPrefix(clientID, "tg:"))
		if id == "" {
			return "", "", false
		}
		return "telegram", id, true
	case strings.HasPrefix(clientID, "wa:"):
		nomer := strings.TrimSpace(strings.TrimPrefix(clientID, "wa:"))
		// jid WhatsApp bisa berbentuk 62812...@s.whatsapp.net
		if at := strings.Index(nomer, "@"); at > 0 {
			nomer = nomer[:at]
		}
		// PanWallet menormalkan WhatsApp ke awalan 62.
		if strings.HasPrefix(nomer, "0") {
			nomer = "62" + nomer[1:]
		}
		if nomer == "" {
			return "", "", false
		}
		return "whatsapp", nomer, true
	}
	return "", "", false
}

// hitungDiskon menentukan potongan harga untuk pembayaran saldo.
//
// Diskon TIDAK pernah membuat harga menyentuh modal: sisanya dipotong supaya
// tidak jual rugi. Quote dan pembuatan order memakai fungsi yang sama, jadi
// harga yang dijanjikan ke pelanggan == harga yang ditagih.
func hitungDiskon(hargaJual, modal, setting int64) int64 {
	if setting <= 0 || hargaJual <= 0 {
		return 0
	}
	sisa := hargaJual - modal - 1 // sisakan minimal 1 rupiah margin
	if sisa <= 0 {
		return 0
	}
	if setting > sisa {
		return sisa
	}
	return setting
}

// diskonSaldo membaca setelan potongan (0 = diskon mati).
func (a *API) diskonSaldo() int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(a.store.GetSetting(settingDiskonSaldo, "0")), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// saldoWallet mengambil wallet pelanggan dari client_id AgenPulsa.
func (a *API) saldoWallet(clientID string) (PanwalletWallet, error) {
	provider, externalID, ok := panwalletIdentitas(clientID)
	if !ok {
		return PanwalletWallet{}, fmt.Errorf("identitas %q tidak punya padanan di PanWallet", clientID)
	}
	return a.pwClient.Resolve(a.store, provider, externalID)
}

// panwalletSaldo menjawab GET /api/v1/saldo: saldo pelanggan + harga bayar saldo.
//
// Dipakai bot untuk menawarkan pilihan bayar. Identitas dari X-Client-Id
// (pola sama dengan limit order aktif); catalog_id opsional untuk sekalian
// menghitung harga setelah diskon.
func (a *API) panwalletSaldo(w http.ResponseWriter, r *http.Request) {
	cid := a.clientID(r)
	if !a.panwalletAktif() {
		writeJSON(w, 200, map[string]any{
			"client_id":   cid,
			"aktif":       false,
			"terdaftar":   false,
			"alasan":      "pembayaran saldo sedang dinonaktifkan admin",
			"topup_bot":   "@" + a.panwalletBotUsername(),
			"topup_url":   a.panwalletBotURL(),
			"min_topup":   a.minTopup(),
			"topup_pesan": a.pesanTopup(0),
		})
		return
	}
	if _, _, ok := panwalletIdentitas(cid); !ok {
		writeJSON(w, 200, map[string]any{
			"client_id":   cid,
			"aktif":       true,
			"terdaftar":   false,
			"alasan":      "identitas ini tidak punya padanan di PanWallet",
			"topup_bot":   "@" + a.panwalletBotUsername(),
			"topup_url":   a.panwalletBotURL(),
			"min_topup":   a.minTopup(),
			"topup_pesan": a.pesanTopup(0),
		})
		return
	}

	wallet, err := a.saldoWallet(cid)
	if err != nil {
		var pe *PanwalletError
		if errors.As(err, &pe) && pe.Status == http.StatusNotFound {
			// WhatsApp/email belum ditautkan ke wallet mana pun.
			writeJSON(w, 200, map[string]any{
				"client_id":   cid,
				"aktif":       true,
				"terdaftar":   false,
				"alasan":      "belum ditautkan ke PanWallet — daftar/ikat dulu lewat bot saldo",
				"topup_bot":   "@" + a.panwalletBotUsername(),
				"topup_url":   a.panwalletBotURL(),
				"min_topup":   a.minTopup(),
				"topup_pesan": a.pesanTopup(0),
			})
			return
		}
		jsonErr(w, 502, "PanWallet: "+err.Error())
		return
	}

	out := map[string]any{
		"client_id":      cid,
		"aktif":          true,
		"terdaftar":      true,
		"public_id":      wallet.PublicID,
		"wallet_user_id": wallet.WalletUserID,
		"saldo":          wallet.Balance,
		"tertahan":       wallet.Held,
		"tersedia":       wallet.Available,
		"status":         wallet.Status,
		// Top-up HANYA di bot Telegram PanWallet — bot toko tidak bikin QRIS saldo.
		"topup_bot":   "@" + a.panwalletBotUsername(),
		"topup_url":   a.panwalletBotURL(),
		"min_topup":   a.minTopup(),
		"topup_pesan": a.pesanTopup(0),
	}

	// Bot menyebut paketnya -> sekalian harga setelah diskon saldo.
	catalogID, _ := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("catalog_id")), 10, 64)
	if catalogID > 0 {
		if it, err := a.store.GetCatalog(catalogID); err == nil {
			diskon := a.diskonUntukItem(it)
			bayar := it.HargaJual - diskon
			kurang := int64(0)
			if wallet.Available < bayar {
				kurang = bayar - wallet.Available
			}
			out["catalog_id"] = it.ID
			out["label"] = it.Label
			out["harga_normal"] = it.HargaJual
			out["diskon"] = diskon
			out["harga_saldo"] = bayar
			out["cukup"] = kurang == 0
			out["kurang"] = kurang
		}
	}

	writeJSON(w, 200, out)
}

// panwalletCheck (admin): uji URL PanWallet + validitas token produk.
// Dipakai tombol "Test koneksi" di panel — tanpa menyentuh saldo siapa pun.
func (a *API) panwalletCheck(w http.ResponseWriter, r *http.Request) {
	health, tokenOK, err := a.pwClient.Ping(a.store)
	out := map[string]any{
		"ok":       err == nil && health == http.StatusOK && tokenOK,
		"health":   health,
		"token_ok": tokenOK,
	}
	if err != nil {
		out["pesan"] = err.Error()
	} else if health != http.StatusOK {
		out["pesan"] = fmt.Sprintf("PanWallet menjawab HTTP %d di /healthz", health)
	} else if !tokenOK {
		out["pesan"] = "token produk ditolak (HTTP 401) — buat ulang API key produk di panel PanWallet"
	} else {
		out["pesan"] = "PanWallet terhubung, token produk valid"
	}
	writeJSON(w, 200, out)
}

// saldoHold membuat hold untuk satu order lalu menyimpannya di order.
//
// Dipanggil SEBELUM order masuk antre: saldo tidak cukup = order tidak dibuat.
// Harga yang ditagih = harga_jual - diskon (diskon dihitung di sini juga,
// hasilnya sama dengan yang dijanjikan endpoint saldo).
func (a *API) saldoHold(o *db.Order) error {
	if !a.panwalletAktif() {
		return fmt.Errorf("pembayaran saldo sedang dinonaktifkan admin — pilih QRIS")
	}
	wallet, err := a.saldoWallet(o.ClientID)
	if err != nil {
		var pe *PanwalletError
		if errors.As(err, &pe) && pe.Status == http.StatusNotFound {
			return fmt.Errorf("akun ini belum ditautkan ke PanWallet — ikat dulu lewat bot saldo")
		}
		return fmt.Errorf("cek saldo gagal: %w", err)
	}
	if wallet.Status == "blocked" {
		return fmt.Errorf("wallet ini diblokir")
	}

	diskon := hitungDiskon(o.HargaJual, o.Modal, a.diskonSaldo())
	if it, err := a.store.GetCatalog(o.CatalogID); err == nil {
		diskon = a.diskonUntukItem(it)
	}
	bayar := o.HargaJual - diskon
	if bayar <= 0 {
		return fmt.Errorf("harga paket tidak valid untuk bayar saldo")
	}
	if wallet.Available < bayar {
		return &SaldoKurangError{Butuh: bayar, Tersedia: wallet.Available}
	}

	hold, err := a.pwClient.Hold(a.store, wallet.WalletUserID, o.Ref, bayar,
		time.Now().Add(saldoHoldTTL), "hold:"+o.Ref)
	if err != nil {
		return fmt.Errorf("kunci saldo gagal: %w", err)
	}

	o.Diskon = diskon
	o.HargaJual = bayar // harga yang benar-benar ditagih (laporan jadi jujur)
	o.HoldID = hold.ID
	return nil
}

// finalizeHold menuntaskan hold satu order: capture kalau sukses, release kalau gagal.
//
// Idempoten: kunci idempotensi + flag hold_done, jadi aman dipanggil berkali-kali
// (dari notifier maupun dari reconcile).
func (a *API) finalizeHold(o *db.Order) {
	if o.HoldID == "" || o.HoldDone {
		return
	}

	aksi := "release"
	if o.Status == "success" {
		aksi = "capture"
	}

	var err error
	if aksi == "capture" {
		err = a.pwClient.Capture(a.store, o.HoldID, "capture:"+o.Ref)
	} else {
		err = a.pwClient.Release(a.store, o.HoldID, "release:"+o.Ref)
	}

	if err == nil {
		if err := a.store.MarkHoldDone(o.ID); err != nil {
			log.Printf("[SALDO] order #%d %s sukses tapi gagal ditandai: %v", o.ID, aksi, err)
		}
		return
	}

	// 4xx = PanWallet menolak permanen (mis. hold sudah diproses / kedaluwarsa).
	// Mengulang tidak akan mengubah apa pun, jadi hentikan + catat supaya admin lihat.
	var pe *PanwalletError
	if errors.As(err, &pe) && pe.Permanen() {
		log.Printf("[SALDO] order #%d %s DITOLAK PanWallet (permanen, perlu cek manual): %s", o.ID, aksi, pe.Message)
		_ = a.store.MarkHoldDone(o.ID)
		return
	}
	// 5xx / jaringan: coba lagi tick berikutnya.
	log.Printf("[SALDO] order #%d %s gagal sementara, akan dicoba lagi: %v", o.ID, aksi, err)
}

// finalizeHoldTertunda menuntaskan semua hold yang belum selesai.
//
// Jaring pengaman reconcile: menangkap kasus proses mati setelah status final
// ditulis tapi sebelum PanWallet dipanggil (termasuk order cancelled oleh
// guard maintenance yang tidak lewat notifier).
func (a *API) finalizeHoldTertunda() {
	daftar, err := a.store.OrdersPerluFinalisasi(50)
	if err != nil {
		log.Printf("[SALDO] daftar hold tertunda: %v", err)
		return
	}
	for _, o := range daftar {
		a.finalizeHold(o)
	}
}

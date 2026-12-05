// Package api: klien PanWallet (saldo pelanggan) + config live dari settings DB.
//
// Ref: Pan-Wallet/docs/INTEGRASI.md — bot toko tidak memegang saldo; ia hanya
// menukar identitas, cek saldo, lalu hold -> capture/release.
package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jhopan/agenpulsa-server/internal/db"
)

// PanwalletConfig konfigurasi klien PanWallet.
type PanwalletConfig struct {
	BaseURL string // PANWALLET_URL, mis. http://127.0.0.1:8090 atau https://panwallet.jhopan.my.id
	Token   string // PANWALLET_TOKEN (token produk, scope produk)
	Timeout time.Duration
}

// LoadPanwalletConfig baca dari env; kosong = fitur saldo mati (order QRIS tetap jalan).
func LoadPanwalletConfig() PanwalletConfig {
	return PanwalletConfig{
		BaseURL: strings.TrimRight(os.Getenv("PANWALLET_URL"), "/"),
		Token:   strings.TrimSpace(os.Getenv("PANWALLET_TOKEN")),
		Timeout: 15 * time.Second,
	}
}

// Enabled true kalau base URL + token produk tersedia.
func (c PanwalletConfig) Enabled() bool { return c.BaseURL != "" && c.Token != "" }

// PanwalletWallet jawaban resolve identitas & cek saldo.
type PanwalletWallet struct {
	WalletUserID string `json:"wallet_user_id"`
	PublicID     string `json:"public_id"`
	Balance      int64  `json:"balance"`
	Held         int64  `json:"held"`
	Available    int64  `json:"available"`
	Status       string `json:"status"`
	IsNew        bool   `json:"is_new"`
}

// PanwalletHold jawaban pembuatan hold.
type PanwalletHold struct {
	ID          string `json:"id"`
	ReferenceID string `json:"reference_id"`
	Amount      int64  `json:"amount"`
	Status      string `json:"status"`
}

// PanwalletError error dari PanWallet beserta kode HTTP-nya.
//
// Kode disimpan supaya pemanggil bisa membedakan permanen (4xx) dari sementara
// (5xx/jaringan) tanpa mencocokkan teks pesan.
type PanwalletError struct {
	Status  int
	Message string
}

func (e *PanwalletError) Error() string { return e.Message }

// Permanen true kalau mengulang permintaan yang sama tidak akan berubah.
func (e *PanwalletError) Permanen() bool { return e.Status >= 400 && e.Status < 500 }

// PanwalletClient klien HTTP PanWallet. Config dibaca LIVE dari settings DB
// (diubah dari web admin -> Pengaturan, tanpa rebuild/restart); env hanya seed awal.
type PanwalletClient struct {
	http *http.Client
}

func NewPanwalletClient(cfg PanwalletConfig) *PanwalletClient {
	return &PanwalletClient{http: &http.Client{Timeout: cfg.Timeout}}
}

// liveCfg: settings DB = sumber kebenaran, env cuma bootstrap pertama kali.
// Pola sama dengan PaypanClient supaya satu setting satu tempat edit.
func (c *PanwalletClient) liveCfg(store *db.Store) PanwalletConfig {
	seed := func(key, env string) {
		if strings.TrimSpace(store.GetSetting(key, "")) == "" && strings.TrimSpace(os.Getenv(env)) != "" {
			_ = store.SetSetting(key, strings.TrimSpace(os.Getenv(env)))
		}
	}
	seed("panwallet_url", "PANWALLET_URL")
	seed("panwallet_token", "PANWALLET_TOKEN")

	return PanwalletConfig{
		BaseURL: strings.TrimRight(store.GetSetting("panwallet_url", ""), "/"),
		Token:   strings.TrimSpace(store.GetSetting("panwallet_token", "")),
		Timeout: 15 * time.Second,
	}
}

// Ping cek PanWallet tanpa menyentuh saldo: /healthz (tanpa token) + satu
// request ber-token ke wallet dummy.
//
// 404 = token diterima (wallet tidak ada), 401 = token salah. Dipakai tombol
// "Test koneksi" di panel admin.
func (c *PanwalletClient) Ping(store *db.Store) (health int, tokenOK bool, err error) {
	cfg := c.liveCfg(store)
	if !cfg.Enabled() {
		return 0, false, fmt.Errorf("PanWallet URL/token belum diisi")
	}
	resp, err := c.http.Get(cfg.BaseURL + "/healthz")
	if err != nil {
		return 0, false, fmt.Errorf("hubungi PanWallet: %w", err)
	}
	health = resp.StatusCode
	_ = resp.Body.Close()

	req, err := http.NewRequest(http.MethodGet,
		cfg.BaseURL+"/v1/wallets/00000000-0000-0000-0000-000000000000", nil)
	if err != nil {
		return health, false, err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	resp2, err := c.http.Do(req)
	if err != nil {
		return health, false, fmt.Errorf("cek token: %w", err)
	}
	defer resp2.Body.Close()
	tokenOK = resp2.StatusCode != http.StatusUnauthorized
	return health, tokenOK, nil
}

// do mengirim satu request JSON dan men-decode jawaban ke target.
//
// idemKey kosong = tanpa header Idempotency-Key.
func (c *PanwalletClient) do(cfg PanwalletConfig, method, path, idemKey string, body, target any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequest(method, cfg.BaseURL+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("hubungi PanWallet: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		pesan := fmt.Sprintf("PanWallet balas HTTP %d", resp.StatusCode)
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			pesan = e.Error
		}
		return &PanwalletError{Status: resp.StatusCode, Message: pesan}
	}
	if target == nil {
		return nil
	}
	return json.Unmarshal(raw, target)
}

// Resolve menukar identitas channel jadi wallet pelanggan.
//
// Telegram otomatis dibuatkan wallet; whatsapp/email harus sudah ditautkan dulu
// (kalau belum, PanWallet balas 404).
func (c *PanwalletClient) Resolve(store *db.Store, provider, externalID string) (PanwalletWallet, error) {
	cfg := c.liveCfg(store)
	if cfg.BaseURL == "" {
		return PanwalletWallet{}, fmt.Errorf("PanWallet belum dikonfigurasi")
	}
	var w PanwalletWallet
	err := c.do(cfg, http.MethodPost, "/v1/identity/resolve", "", map[string]any{
		"provider":    provider,
		"external_id": externalID,
	}, &w)
	return w, err
}

// Saldo membaca saldo terkini lewat public_id (endpoint publik, tanpa token).
func (c *PanwalletClient) Saldo(store *db.Store, publicID string) (PanwalletWallet, error) {
	cfg := c.liveCfg(store)
	if cfg.BaseURL == "" {
		return PanwalletWallet{}, fmt.Errorf("PanWallet belum dikonfigurasi")
	}
	var w PanwalletWallet
	err := c.do(cfg, http.MethodGet, "/v1/public/"+url.PathEscape(publicID), "", nil, &w)
	return w, err
}

// Hold mengunci saldo pelanggan untuk satu order.
func (c *PanwalletClient) Hold(store *db.Store, walletUserID, ref string, amount int64, expiresAt time.Time, idemKey string) (PanwalletHold, error) {
	cfg := c.liveCfg(store)
	if !cfg.Enabled() {
		return PanwalletHold{}, fmt.Errorf("PanWallet belum dikonfigurasi")
	}
	var h PanwalletHold
	err := c.do(cfg, http.MethodPost, "/v1/holds", idemKey, map[string]any{
		"wallet_user_id": walletUserID,
		"reference_id":   ref,
		"amount":         amount,
		"expires_at":     expiresAt.UTC().Format(time.RFC3339),
	}, &h)
	return h, err
}

// Capture memotong saldo yang sudah ditahan (order sukses).
func (c *PanwalletClient) Capture(store *db.Store, holdID, idemKey string) error {
	cfg := c.liveCfg(store)
	if !cfg.Enabled() {
		return fmt.Errorf("PanWallet belum dikonfigurasi")
	}
	return c.do(cfg, http.MethodPost, "/v1/holds/"+url.PathEscape(holdID)+"/capture", idemKey, nil, nil)
}

// Release melepas hold tanpa memotong saldo (order gagal).
func (c *PanwalletClient) Release(store *db.Store, holdID, idemKey string) error {
	cfg := c.liveCfg(store)
	if !cfg.Enabled() {
		return fmt.Errorf("PanWallet belum dikonfigurasi")
	}
	return c.do(cfg, http.MethodPost, "/v1/holds/"+url.PathEscape(holdID)+"/release", idemKey, nil, nil)
}

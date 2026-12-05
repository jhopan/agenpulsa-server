package db

import (
	"database/sql"
	"time"
)

const wib = "Asia/Jakarta"

var wibLoc = mustLoc()

func mustLoc() *time.Location {
	loc, err := time.LoadLocation(wib)
	if err != nil {
		// Fallback: WIB = UTC+7 tetap.
		return time.FixedZone("WIB", 7*3600)
	}
	return loc
}

func NowWIB() time.Time { return time.Now().In(wibLoc) }

func WIBLoc() *time.Location { return wibLoc }

// ---------- Catalog ----------

type CatalogItem struct {
	ID        int64  `json:"id"`
	Label     string `json:"label"`
	Tab       string `json:"tab"`
	Cari      string `json:"cari"`
	Voucher   string `json:"voucher"`
	Operator  string `json:"operator"` // provider paket (guard nomor user)
	HargaMax  int64  `json:"harga_max"`
	HargaJual int64  `json:"harga_jual"`
	// DiskonSaldo: override diskon bayar saldo untuk item ini (rupiah).
	// 0 = pakai setting global `diskon_saldo`.
	DiskonSaldo int64 `json:"diskon_saldo"`
	Aktif       bool  `json:"aktif"`
}

func (s *Store) ListCatalog(onlyActive bool) ([]CatalogItem, error) {
	q := "SELECT id,label,tab,cari,COALESCE(voucher,''),COALESCE(operator,''),harga_max,harga_jual,COALESCE(diskon_saldo,0),aktif FROM catalog"
	if onlyActive {
		q += " WHERE aktif=1"
	}
	q += " ORDER BY id"
	rows, err := s.DB.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CatalogItem
	for rows.Next() {
		var it CatalogItem
		var aktif int
		if err := rows.Scan(&it.ID, &it.Label, &it.Tab, &it.Cari, &it.Voucher, &it.Operator, &it.HargaMax, &it.HargaJual, &it.DiskonSaldo, &aktif); err != nil {
			return nil, err
		}
		it.Aktif = aktif == 1
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Store) GetCatalog(id int64) (*CatalogItem, error) {
	var it CatalogItem
	var aktif int
	err := s.DB.QueryRow("SELECT id,label,tab,cari,COALESCE(voucher,''),COALESCE(operator,''),harga_max,harga_jual,COALESCE(diskon_saldo,0),aktif FROM catalog WHERE id=?", id).
		Scan(&it.ID, &it.Label, &it.Tab, &it.Cari, &it.Voucher, &it.Operator, &it.HargaMax, &it.HargaJual, &it.DiskonSaldo, &aktif)
	if err != nil {
		return nil, err
	}
	it.Aktif = aktif == 1
	return &it, nil
}

func (s *Store) UpsertCatalog(it *CatalogItem) (int64, error) {
	aktif := 0
	if it.Aktif {
		aktif = 1
	}
	if it.DiskonSaldo < 0 {
		it.DiskonSaldo = 0
	}
	if it.ID > 0 {
		_, err := s.DB.Exec("UPDATE catalog SET label=?,tab=?,cari=?,voucher=?,operator=?,harga_max=?,harga_jual=?,diskon_saldo=?,aktif=? WHERE id=?",
			it.Label, it.Tab, it.Cari, it.Voucher, it.Operator, it.HargaMax, it.HargaJual, it.DiskonSaldo, aktif, it.ID)
		return it.ID, err
	}
	r, err := s.DB.Exec("INSERT INTO catalog(label,tab,cari,voucher,operator,harga_max,harga_jual,diskon_saldo,aktif) VALUES(?,?,?,?,?,?,?,?,?)",
		it.Label, it.Tab, it.Cari, it.Voucher, it.Operator, it.HargaMax, it.HargaJual, it.DiskonSaldo, aktif)
	if err != nil {
		return 0, err
	}
	return r.LastInsertId()
}

func (s *Store) DeleteCatalog(id int64) error {
	_, err := s.DB.Exec("DELETE FROM catalog WHERE id=?", id)
	return err
}

// ---------- Order history cleanup ----------

func (s *Store) DeleteOrder(id int64) error {
	_, err := s.DB.Exec("DELETE FROM orders WHERE id=?", id)
	return err
}

func (s *Store) DeleteOrdersByStatus(status string) (int64, error) {
	r, err := s.DB.Exec("DELETE FROM orders WHERE status=?", status)
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}

func (s *Store) DeleteAllOrders() (int64, error) {
	r, err := s.DB.Exec("DELETE FROM orders")
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}

// ---------- Orders ----------

type Order struct {
	ID          int64  `json:"id"`
	Ref         string `json:"ref"`
	Nomor       string `json:"nomor"`
	CatalogID   int64  `json:"catalog_id"`
	Label       string `json:"label"`
	Modal       int64  `json:"modal"`
	HargaJual   int64  `json:"harga_jual"`
	Status      string `json:"status"`
	OrderIDIsip string `json:"order_id_isipulsa"`
	Pesan       string `json:"pesan"`
	InvoiceID   string `json:"invoice_id"`
	ExpiresAt   int64  `json:"expires_at"` // unix deadline bayar invoice
	Sumber      string `json:"sumber"`
	ClientID    string `json:"client_id"` // identitas user (tg:<chat_id> / wa:<jid>) - limit order aktif
	ChatID      string `json:"chat_id"`
	CallbackURL string `json:"callback_url"`
	Diskon      int64  `json:"diskon"`    // potongan harga karena bayar saldo
	HoldID      string `json:"hold_id"`   // hold PanWallet (kosong = bukan bayar saldo)
	HoldDone    bool   `json:"hold_done"` // hold sudah di-capture/release
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

// DeadlineUnix: batas akhir bayar order = dibuat + 5 menit (WIB).
// Dipakai expire pending: lewat batas ini order dianggap expired.
func (o *Order) DeadlineUnix() int64 {
	created, err := time.ParseInLocation("2006-01-02 15:04:05", o.CreatedAt, WIBLoc())
	if err != nil {
		return 0 // timestamp gak valid -> jangan expire (biar aman)
	}
	return created.Add(5 * time.Minute).Unix()
}

const orderCols = "id,COALESCE(ref,''),COALESCE(nomor,''),COALESCE(catalog_id,0),label,modal,harga_jual,status,COALESCE(order_id_isipulsa,''),COALESCE(pesan,''),COALESCE(invoice_id,''),COALESCE(expires_at,0),sumber,COALESCE(client_id,''),COALESCE(chat_id,''),COALESCE(callback_url,''),COALESCE(diskon,0),COALESCE(hold_id,''),COALESCE(hold_done,0),created_at,updated_at"

func scanOrder(sc interface{ Scan(...any) error }) (*Order, error) {
	var o Order
	var holdDone int
	err := sc.Scan(&o.ID, &o.Ref, &o.Nomor, &o.CatalogID, &o.Label, &o.Modal, &o.HargaJual, &o.Status,
		&o.OrderIDIsip, &o.Pesan, &o.InvoiceID, &o.ExpiresAt, &o.Sumber, &o.ClientID, &o.ChatID, &o.CallbackURL,
		&o.Diskon, &o.HoldID, &holdDone, &o.CreatedAt, &o.UpdatedAt)
	if err != nil {
		return nil, err
	}
	o.HoldDone = holdDone == 1
	return &o, nil
}

func (s *Store) CreateOrder(o *Order) (int64, error) {
	now := NowWIB().Format("2006-01-02 15:04:05")
	if o.CreatedAt == "" {
		o.CreatedAt, o.UpdatedAt = now, now
	}
	var catalogID any
	if o.CatalogID > 0 {
		catalogID = o.CatalogID
	}
	holdDone := 0
	if o.HoldDone {
		holdDone = 1
	}
	r, err := s.DB.Exec(`INSERT INTO orders(ref,nomor,catalog_id,label,modal,harga_jual,status,order_id_isipulsa,pesan,invoice_id,expires_at,sumber,client_id,chat_id,callback_url,diskon,hold_id,hold_done,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		o.Ref, o.Nomor, catalogID, o.Label, o.Modal, o.HargaJual, o.Status, o.OrderIDIsip, o.Pesan, o.InvoiceID, o.ExpiresAt, o.Sumber, o.ClientID, o.ChatID, o.CallbackURL, o.Diskon, o.HoldID, holdDone, o.CreatedAt, o.UpdatedAt)
	if err != nil {
		return 0, err
	}
	return r.LastInsertId()
}

// SetOrderHold menyimpan id hold PanWallet ke order (pembayaran pakai saldo).
func (s *Store) SetOrderHold(id int64, holdID string) error {
	_, err := s.DB.Exec("UPDATE orders SET hold_id=?,updated_at=? WHERE id=?",
		holdID, NowWIB().Format("2006-01-02 15:04:05"), id)
	return err
}

// MarkHoldDone menandai hold order sudah dituntaskan (capture/release) di PanWallet.
func (s *Store) MarkHoldDone(id int64) error {
	_, err := s.DB.Exec("UPDATE orders SET hold_done=1,updated_at=? WHERE id=?",
		NowWIB().Format("2006-01-02 15:04:05"), id)
	return err
}

// OrdersPerluFinalisasi mencari order ber-saldo yang holdnya belum dituntaskan.
//
// Jaring pengaman: kalau proses mati tepat setelah status final ditulis tapi
// sebelum PanWallet dipanggil, reconcile yang menuntaskannya.
func (s *Store) OrdersPerluFinalisasi(limit int) ([]*Order, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.DB.Query("SELECT "+orderCols+` FROM orders
		WHERE COALESCE(hold_id,'') <> '' AND COALESCE(hold_done,0)=0
		  AND status IN ('success','failed','cancelled')
		ORDER BY id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func (s *Store) GetOrder(id int64) (*Order, error) {
	return scanOrder(s.DB.QueryRow("SELECT "+orderCols+" FROM orders WHERE id=?", id))
}

func (s *Store) GetOrderByRef(ref string) (*Order, error) {
	return scanOrder(s.DB.QueryRow("SELECT "+orderCols+" FROM orders WHERE ref=?", ref))
}

func (s *Store) ListOrders(status string, limit int) ([]*Order, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := "SELECT " + orderCols + " FROM orders"
	var args []any
	if status != "" {
		q += " WHERE status=?"
		args = append(args, status)
	}
	q += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func (s *Store) UpdateOrderStatus(id int64, status, pesan, orderIDIsip string) error {
	_, err := s.DB.Exec("UPDATE orders SET status=?,pesan=?,order_id_isipulsa=CASE WHEN ?='' THEN order_id_isipulsa ELSE ? END,updated_at=? WHERE id=?",
		status, pesan, orderIDIsip, orderIDIsip, NowWIB().Format("2006-01-02 15:04:05"), id)
	return err
}

// UpdateOrderStatusIf: update status HANYA kalau status sekarang masih
// `from`. Return true kalau benar-benar berubah (RowsAffected=1).
//
// Dipakai expire/watchdog: mencegah notif dobel + mencegah 2 goroutine
// memproses order yang sama. Kalau DB sibuk (SQLITE_BUSY) -> false, dan
// caller TIDAK boleh kirim notif (nanti dicoba tick berikutnya).
func (s *Store) UpdateOrderStatusIf(id int64, from, to, pesan, orderIDIsip string) (bool, error) {
	res, err := s.DB.Exec(`UPDATE orders SET status=?,pesan=?,order_id_isipulsa=CASE WHEN ?='' THEN order_id_isipulsa ELSE ? END,updated_at=?
		WHERE id=? AND status=?`,
		to, pesan, orderIDIsip, orderIDIsip, NowWIB().Format("2006-01-02 15:04:05"), id, from)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// SetOrderInvoice simpan id invoice paypan ke order.
func (s *Store) SetOrderInvoice(id int64, invoiceID string, expiresAt int64) error {
	_, err := s.DB.Exec("UPDATE orders SET invoice_id=?,expires_at=?,updated_at=? WHERE id=?",
		invoiceID, expiresAt, NowWIB().Format("2006-01-02 15:04:05"), id)
	return err
}

// GetOrderByInvoice cari order by invoice paypan (untuk webhook order.paid).
func (s *Store) GetOrderByInvoice(invoiceID string) (*Order, error) {
	return scanOrder(s.DB.QueryRow("SELECT "+orderCols+" FROM orders WHERE invoice_id=?", invoiceID))
}

// PopNextQueued ambil satu order terlama berstatus queued (FIFO).
// PopNextQueued ambil satu order queued dan LANGSUNG claim (status=running)
// dalam satu transaksi. Tanpa claim atomik, 2 worker bisa ambil order yang
// sama -> order dieksekusi 2x -> pulsa dobel untuk satu pembayaran.
//
// Return nil,nil = tidak ada antrian.
func (s *Store) PopNextQueued() (*Order, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() // no-op kalau sudah commit

	o, err := scanOrder(tx.QueryRow("SELECT " + orderCols + " FROM orders WHERE status='queued' ORDER BY id ASC LIMIT 1"))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// claim: hanya kalau masih 'queued' (RowsAffected=1 = berhasil claim)
	res, err := tx.Exec("UPDATE orders SET status='running',pesan='memproses order...',updated_at=? WHERE id=? AND status='queued'",
		NowWIB().Format("2006-01-02 15:04:05"), o.ID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		// sudah diambil worker lain - coba lagi tick berikutnya
		return nil, nil
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	o.Status = "running"
	o.Pesan = "memproses order..."
	return o, nil
}

// StuckRunning: order yang masih 'running' tapi sudah lama (server crash
// di tengah jalan). Dipakai watchdog. Umur minimum = 10 menit.
func (s *Store) StuckRunning(olderThan time.Duration) ([]*Order, error) {
	cutoff := NowWIB().Add(-olderThan).Format("2006-01-02 15:04:05")
	rows, err := s.DB.Query("SELECT "+orderCols+" FROM orders WHERE status='running' AND updated_at<?", cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var stuck []*Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		stuck = append(stuck, o)
	}
	return stuck, rows.Err()
}

// ListOrdersSince: order dibuat setelah timestamp tertentu (untuk backup).
func (s *Store) ListOrdersSince(since string, limit int) ([]*Order, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.DB.Query("SELECT "+orderCols+" FROM orders WHERE created_at>? ORDER BY id ASC LIMIT ?", since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// StuckQueued: order 'queued' yang sudah lama nunggu worker (mis. worker
// tertahan, mis. proses isipulsa lambat). Kalau kelamaan -> failed + notif,
// biar gak nyangkut diam-diam.
func (s *Store) StuckQueued(olderThan time.Duration) ([]*Order, error) {
	cutoff := NowWIB().Add(-olderThan).Format("2006-01-02 15:04:05")
	rows, err := s.DB.Query("SELECT "+orderCols+" FROM orders WHERE status='queued' AND updated_at<?", cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// CountActiveByClient: jumlah order aktif (pending_payment / queued / running)
// dari satu identitas user. Dipakai limit: max 3 order aktif per user.
func (s *Store) CountActiveByClient(clientID string) (int, error) {
	if clientID == "" {
		return 0, nil
	}
	var n int
	err := s.DB.QueryRow(`SELECT COUNT(*) FROM orders
		WHERE COALESCE(client_id,'')=? AND status IN ('pending_payment','queued','running')`, clientID).Scan(&n)
	return n, err
}

// ---------- Laporan ----------

type Laporan struct {
	Periode string `json:"periode"`
	Sukses  int    `json:"sukses"`
	Gagal   int    `json:"gagal"`
	Modal   int64  `json:"modal"`
	Omzet   int64  `json:"omzet"`
	Profit  int64  `json:"profit"`
}

func (s *Store) Report(days int) (*Laporan, error) {
	since := NowWIB().AddDate(0, 0, -days).Format("2006-01-02")
	l := &Laporan{}
	err := s.DB.QueryRow(`SELECT
		COALESCE(SUM(CASE WHEN status='success' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN status='failed' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN status='success' THEN modal ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN status='success' THEN harga_jual ELSE 0 END),0)
		FROM orders WHERE substr(created_at,1,10)>=?`, since).
		Scan(&l.Sukses, &l.Gagal, &l.Modal, &l.Omzet)
	l.Profit = l.Omzet - l.Modal
	return l, err
}

// ---------- Schedules ----------

type Schedule struct {
	ID            int64  `json:"id"`
	Tipe          string `json:"tipe"`
	Label         string `json:"label"`
	CatalogID     int64  `json:"catalog_id"`
	Nomor         string `json:"nomor"`
	Jam           string `json:"jam"`
	IntervalHari  int    `json:"interval_hari"`
	TerakhirJalan string `json:"terakhir_jalan"`
	Aktif         bool   `json:"aktif"`
	ChatID        string `json:"chat_id"`
}

func (s *Store) ListSchedules() ([]Schedule, error) {
	rows, err := s.DB.Query(`SELECT id,tipe,label,COALESCE(catalog_id,0),nomor,jam,interval_hari,COALESCE(terakhir_jalan,''),aktif,COALESCE(chat_id,'') FROM schedules ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Schedule
	for rows.Next() {
		var sc Schedule
		var aktif int
		if err := rows.Scan(&sc.ID, &sc.Tipe, &sc.Label, &sc.CatalogID, &sc.Nomor, &sc.Jam, &sc.IntervalHari, &sc.TerakhirJalan, &aktif, &sc.ChatID); err != nil {
			return nil, err
		}
		sc.Aktif = aktif == 1
		out = append(out, sc)
	}
	return out, rows.Err()
}

func (s *Store) UpsertSchedule(sc *Schedule) (int64, error) {
	aktif := 0
	if sc.Aktif {
		aktif = 1
	}
	if sc.ID > 0 {
		_, err := s.DB.Exec(`UPDATE schedules SET tipe=?,label=?,catalog_id=?,nomor=?,jam=?,interval_hari=?,terakhir_jalan=?,aktif=?,chat_id=? WHERE id=?`,
			sc.Tipe, sc.Label, sc.CatalogID, sc.Nomor, sc.Jam, sc.IntervalHari, sc.TerakhirJalan, aktif, sc.ChatID, sc.ID)
		return sc.ID, err
	}
	r, err := s.DB.Exec(`INSERT INTO schedules(tipe,label,catalog_id,nomor,jam,interval_hari,terakhir_jalan,aktif,chat_id) VALUES(?,?,?,?,?,?,?,?,?)`,
		sc.Tipe, sc.Label, sc.CatalogID, sc.Nomor, sc.Jam, sc.IntervalHari, sc.TerakhirJalan, aktif, sc.ChatID)
	if err != nil {
		return 0, err
	}
	return r.LastInsertId()
}

func (s *Store) DeleteSchedule(id int64) error {
	_, err := s.DB.Exec("DELETE FROM schedules WHERE id=?", id)
	return err
}

func (s *Store) SetScheduleLastRun(id int64, tanggal string) error {
	_, err := s.DB.Exec("UPDATE schedules SET terakhir_jalan=? WHERE id=?", tanggal, id)
	return err
}

// ---------- Contacts ----------

func (s *Store) ListContacts() (map[string]string, error) {
	rows, err := s.DB.Query("SELECT nama,nomor FROM contacts ORDER BY nama")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var n, no string
		if err := rows.Scan(&n, &no); err != nil {
			return nil, err
		}
		out[n] = no
	}
	return out, rows.Err()
}

func (s *Store) UpsertContact(nama, nomor string) error {
	_, err := s.DB.Exec("INSERT INTO contacts(nama,nomor) VALUES(?,?) ON CONFLICT(nama) DO UPDATE SET nomor=excluded.nomor", nama, nomor)
	return err
}

func (s *Store) DeleteContact(nama string) error {
	_, err := s.DB.Exec("DELETE FROM contacts WHERE nama=?", nama)
	return err
}

// ---------- Settings ----------

func (s *Store) GetSetting(key, def string) string {
	var v string
	err := s.DB.QueryRow("SELECT value FROM settings WHERE key=?", key).Scan(&v)
	if err != nil || v == "" {
		return def
	}
	return v
}

func (s *Store) SetSetting(key, value string) error {
	_, err := s.DB.Exec("INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", key, value)
	return err
}

// ---------- API keys ----------

type APIKey struct {
	Key        string `json:"key"`
	Nama       string `json:"nama"`
	BolehOrder bool   `json:"boleh_order"`
	BolehAdmin bool   `json:"boleh_admin"`
}

func (s *Store) CheckAPIKey(key string) (*APIKey, error) {
	var k APIKey
	var o, a int
	err := s.DB.QueryRow("SELECT key,nama,boleh_order,boleh_admin FROM api_keys WHERE key=?", key).Scan(&k.Key, &k.Nama, &o, &a)
	if err != nil {
		return nil, err
	}
	k.BolehOrder, k.BolehAdmin = o == 1, a == 1
	return &k, nil
}

func (s *Store) ListAPIKeys() ([]APIKey, error) {
	rows, err := s.DB.Query("SELECT key,nama,boleh_order,boleh_admin FROM api_keys ORDER BY nama")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIKey
	for rows.Next() {
		var k APIKey
		var o, a int
		if err := rows.Scan(&k.Key, &k.Nama, &o, &a); err != nil {
			return nil, err
		}
		k.BolehOrder, k.BolehAdmin = o == 1, a == 1
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *Store) UpsertAPIKey(k *APIKey) error {
	o, a := 0, 0
	if k.BolehOrder {
		o = 1
	}
	if k.BolehAdmin {
		a = 1
	}
	_, err := s.DB.Exec(`INSERT INTO api_keys(key,nama,boleh_order,boleh_admin) VALUES(?,?,?,?)
		ON CONFLICT(key) DO UPDATE SET nama=excluded.nama,boleh_order=excluded.boleh_order,boleh_admin=excluded.boleh_admin`,
		k.Key, k.Nama, o, a)
	return err
}

func (s *Store) DeleteAPIKey(key string) error {
	_, err := s.DB.Exec("DELETE FROM api_keys WHERE key=?", key)
	return err
}

# gateway-service

REST publik untuk merchant, halaman bayar, dan dashboard. Service ini juga menangani login, API key, dan rate limit.

Repository ini adalah bagian dari Payment Orchestration Gateway dan dipasang sebagai submodule di [payment-platform](https://github.com/shoelfikar/payment-platform), yang memuat cara menjalankan seluruh sistem.

> Service ini sedang dibangun. Yang sudah ada adalah API pembayaran, refund, dan data halaman bayar untuk QRIS, virtual account BCA, OVO, DANA, dan ShopeePay, serta login dan daftar pembayaran untuk dashboard. Rate limit belum ada, termasuk untuk login.

## API

Kontrak API merchant, notifikasi, dan API admin ada di [openapi.yaml](openapi.yaml). Perubahan endpoint, field, atau kode error di kode juga mengubah berkas itu, dan tes gagal jika rute, kode error, atau jawaban handler berbeda dari sana.

Tiap permintaan ke `/v1/payments` memakai API key di header `Authorization: Bearer <key>`. Key dibuat dan dicabut lewat perintah di bawah. Key hanya ditampilkan satu kali, dan database hanya menyimpan hash-nya.

```bash
gateway-service api-key create <ID merchant>
gateway-service api-key revoke <ID key>
```

### Membuat pembayaran

```bash
curl -i http://127.0.0.1:18080/v1/payments \
  -H "Authorization: Bearer $API_KEY" \
  -H "Idempotency-Key: $(uuidgen)" \
  -d '{"order_reference":"order-1","amount_idr":10000,"method":"qris"}'
```

| Field | Aturan |
|---|---|
| `order_reference` | 1 sampai 100 karakter. Satu pesanan hanya punya satu pembayaran |
| `amount_idr` | Bilangan bulat rupiah. 1 sampai 10.000.000 untuk `qris`, 10.000 sampai 50.000.000 untuk `va`, 100 sampai 20.000.000 untuk `ovo` dan `dana`, dan 1 sampai 20.000.000 untuk `shopeepay` |
| `method` | `qris`, `va` untuk virtual account BCA, `ovo`, `dana`, atau `shopeepay` |
| `customer_phone` | Wajib untuk `ovo`, dan ditolak untuk metode lain. Nomor ponsel Indonesia yang terdaftar di OVO, misalnya `081234567890`. Nomor ini diteruskan ke provider dan tidak disimpan |

Untuk OVO, pastikan nomornya benar sebelum mengirim. Permintaan bayar langsung masuk ke ponsel itu, dan percobaan lain ditolak sampai OVO menyatakan gagal atau kedaluwarsa, paling lama 17 menit.

DOKU baru menjawab setelah pelanggan bertindak di aplikasi OVO. Jawaban 201 untuk OVO lewat DOKU tidak menunggunya, jadi percobaannya masih `sending`. Permintaan ulang dengan key yang sama mendapat jawaban yang sama. Hasilnya datang lewat notifikasi atau `GET /v1/payments/{id}`.

Jawaban 201 memuat ID pembayaran, `checkout_url`, dan daftar percobaan. Arahkan pelanggan ke `checkout_url`.

`GET /v1/payments/{id}` mengembalikan bentuk yang sama dengan status terbaru.

### Mengembalikan uang

```bash
curl -i http://127.0.0.1:18080/v1/payments/$PAYMENT_ID/refunds \
  -H "Authorization: Bearer $API_KEY" \
  -H "Idempotency-Key: $(uuidgen)" \
  -d '{"amount_idr":3000}'
```

| Field | Aturan |
|---|---|
| `amount_idr` | Bilangan bulat rupiah, paling banyak sisa yang belum dikembalikan. Kirim seluruh jumlahnya untuk refund penuh |
| `attempt_id` | Hanya wajib jika beberapa percobaan pembayaran itu lunas |

QRIS, DANA, dan ShopeePay mendukung refund. VA dan OVO tidak. Jawaban 201 memuat `id`, `attempt_id`, `amount_idr`, `status`, dan `created_at`. Status pembayaran tetap `paid`. Status refund yang terbaru ada di `refunds` pada `GET /v1/payments/{id}`.

| Status refund | Arti |
|---|---|
| `sending`, `pending` | Sedang dikirim, atau sedang diproses provider |
| `unknown` | Jawaban provider tidak jelas. Uangnya mungkin sudah kembali, jadi jangan mengembalikannya lewat cara lain |
| `needs_review` | Hasilnya diputuskan admin |
| `succeeded` | Uang sudah dikembalikan |
| `failed` | Uang tidak dikembalikan. Refund baru boleh dibuat dengan key baru |

| Keadaan | Jawaban |
|---|---|
| Refund lain untuk percobaan itu belum selesai | 409 `refund_in_progress` dengan `Retry-After` |
| Pembayaran baru saja lunas dan provider belum siap | 409 `refund_not_ready` dengan `Retry-After` |
| Jumlahnya melebihi sisa | 422 `refund_too_large` |
| Jumlahnya kurang dari seluruh uangnya, untuk ShopeePay lewat Midtrans | 422 `full_refund_only` |
| Admin sudah menangani uangnya di luar sistem | 409 `handled_outside` |
| Tidak ada percobaan yang lunas, atau metodenya tidak mendukung refund | 422 `not_refundable` |
| Beberapa percobaan lunas dan `attempt_id` kosong | 422 `attempt_id_required` |
| Daftar refund di provider tidak bisa dibaca | 503 `providers_unavailable` |

Tidak satu pun dari jawaban di tabel ini disimpan, jadi key yang sama boleh dipakai lagi.

### `Idempotency-Key`

Header ini wajib untuk membuat pembayaran dan refund, dengan 1 sampai 255 karakter ASCII. Jika jawaban tidak sampai, kirim ulang permintaan yang sama persis dengan key yang sama.

| Keadaan | Jawaban |
|---|---|
| Permintaan pertama sudah selesai | Jawaban pertama, dengan header `Idempotent-Replayed: true` |
| Permintaan pertama masih diproses | 409 `request_in_progress` dengan `Retry-After` |
| Key dipakai untuk isi yang berbeda | 422 `idempotency_key_reused` |
| Pesanan sudah punya pembayaran dari key lain | 409 `order_reference_used` dengan `payment_id` |
| Tidak ada provider yang tersedia | 503 `providers_unavailable`. Kirim ulang dengan key yang sama |

Key disimpan 30 hari. Setelah itu, `order_reference` yang sama tetap ditolak, sehingga tidak ada pembayaran kedua. Refund tidak punya perlindungan itu, jadi jangan mengulang permintaan refund yang lebih tua dari 30 hari.

### Status

| Status | Arti |
|---|---|
| `open` | Menunggu pembayaran |
| `paid` | Lunas |
| `expired` | Batas waktu habis. Uang yang datang terlambat tetap mengubahnya menjadi `paid` |

Percobaan berstatus `unknown` berarti jawaban provider tidak jelas. Itu bukan kegagalan, jadi jangan membuat pesanan baru karenanya.

### Data halaman bayar

`GET /v1/checkout/{token}` dipakai oleh halaman bayar di `payment-dashboard`, tanpa API key. Token acak di alamatnya adalah satu-satunya bukti akses, jadi jangan menulisnya di log. Jawabannya tidak memuat ID maupun nama provider.

| `state` | Arti |
|---|---|
| `ready` | Pelanggan bisa membayar dengan `qr_string`, dengan `virtual_account` yang berisi `bank` dan `number`, lewat `redirect_url`, atau di aplikasi OVO |
| `preparing` | Kode, nomor, atau tautan masih dibuat, hasilnya sedang dicari, atau yang hilang sedang diganti. Untuk OVO, permintaannya mungkin sudah ada di ponsel pelanggan |
| `unavailable` | Tidak ada kode, nomor, atau tautan yang bisa dibayar |
| `expired` | Batas waktu habis. Uang yang datang terlambat masih bisa mengubahnya menjadi `paid` |
| `paid` | Lunas |

`method` berisi `qris`, `va`, `ovo`, `dana`, atau `shopeepay` pada `ready` dan `preparing`. `redirect_url` adalah tautan ke DANA atau ShopeePay. OVO tidak punya data untuk ditampilkan, karena permintaannya masuk ke ponsel pelanggan. Pada `ready`, `expires_at` adalah akhir masa kode, nomor, tautan, atau permintaan itu. Permintaan OVO habis 15 menit setelah dibuat, dan tautan DANA dan ShopeePay 30 menit, sebelum pembayarannya kedaluwarsa.

Selama OVO mengunci pembayaran, jawabannya juga memuat `locked_until` dan `server_time`. Hitung sisa waktunya dari selisih keduanya, karena jam di perangkat pelanggan bisa salah.

### API admin

Endpoint ini dipakai oleh `payment-dashboard`. Admin dibuat lewat perintah, dan password acaknya hanya tampil satu kali. `reset-password` mengganti password dan mengakhiri semua sesi admin itu.

```bash
gateway-service admin create <email>
gateway-service admin reset-password <email>
```

| Endpoint | Kegunaan |
|---|---|
| `POST /v1/admin/session` | Login dengan `email` dan `password`. Jawaban 201 memuat `token` dan `expires_at` |
| `DELETE /v1/admin/session` | Logout |
| `GET /v1/admin/openapi.yaml` | Kontrak API untuk halaman dokumentasi di dashboard |
| `GET /v1/admin/payments` | 50 pembayaran terbaru. Filter: `status`, `method`, `provider`. Jika `more` bernilai `true`, kirim ID terakhir di `after`. ID yang tidak sah dijawab 404 |
| `GET /v1/admin/payments/{id}` | Satu pembayaran |
| `POST /v1/admin/payments/{id}/refunds` | Membuat refund untuk pembayaran merchant mana pun. Header, isi, dan jawabannya sama dengan refund dari merchant. Key tiap admin terpisah |
| `POST /v1/admin/payments/{id}/refunds/{refund_id}/decision` | Memutuskan refund berstatus `needs_review` dengan `status` berisi `succeeded` atau `failed`, dan `note`. Jawabannya pembayaran itu |
| `GET /v1/admin/reviews` | 50 tinjauan terbaru. Filter: `status` berisi `open` atau `done`. Halaman berikutnya memakai `more` dan `after`, sama seperti daftar pembayaran |
| `POST /v1/admin/reviews/{id}/done` | Menandai tinjauan selesai di luar sistem dengan `note`. Jawabannya tinjauan itu |

Selain login, tiap permintaan memakai `Authorization: Bearer <token>`. Sesi berlaku 12 jam, dan database hanya menyimpan hash token-nya. Password disimpan sebagai hash argon2id, yang dihitung satu per satu supaya banyak login sekaligus tidak menghabiskan memori.

Isi pembayarannya sama dengan `/v1/payments`. Tiap percobaan ditambah `reference_id`, `provider_transaction_id`, dan `unknown_at`, yaitu waktu saat hasilnya mulai tidak diketahui. `refundable_idr` adalah uang yang masih bisa dikembalikan dari percobaan itu. Isinya 0 jika metodenya tidak mendukung refund atau admin sudah menangani uangnya di luar sistem. Tiap refund ditambah `reference_id`, `provider_refund_id`, `provider_code`, dan `decision`.

Refund menjadi `needs_review` jika hasilnya tetap tidak diketahui dan tidak ada di daftar provider setelah 24 jam. Cari `reference_id`-nya di dashboard provider sebelum memutuskan. Keputusan tidak memindahkan uang, dan `failed` membuat jumlahnya bisa dikembalikan lagi. `note` wajib berisi 1 sampai 1.000 karakter, dan disimpan bersama ID admin dan waktunya. Refund yang tidak menunggu keputusan menjawab 409 `refund_not_in_review`.

Tinjauan adalah uang yang masuk tetapi tidak melunasi pembayaran. `reason` berisi `extra_payment` jika pembayarannya sudah lunas, atau `wrong_amount` jika jumlahnya berbeda dari tagihan. Untuk mengembalikan uangnya, buat refund dengan `attempt_id` dari tinjauan itu. Tinjauan menjadi `done` setelah semua uangnya kembali. `refundable_idr` bernilai 0 jika uang itu tidak bisa di-refund dari sini, yaitu untuk metode tanpa refund dan untuk transaksi kedua dari percobaan yang sama. Kembalikan uang itu sendiri, lalu tandai selesai. Selama `refund_in_progress` bernilai `true`, tinjauan tidak bisa ditandai selesai dan jawabannya 409 `refund_in_progress`. Setelah ditandai selesai, uang itu tidak bisa di-refund lagi, supaya tidak kembali dua kali. Aturan `note` sama dengan di atas, dan tinjauan yang sudah selesai menjawab 409 `review_done`.

## Konfigurasi

Service memanggil `payment-service` lewat gRPC dengan mTLS. `TLS_DIR` harus menunjuk ke folder berisi `tls.crt`, `tls.key`, dan `ca.crt`. `CHECKOUT_URL` adalah awal alamat halaman bayar, dan token pembayaran ditambahkan di belakangnya.

`DATABASE_URL` harus menunjuk ke database `payment_gateway` dengan user bernama sama. Saat mulai, service menjalankan berkas baru di `migrations/`. Database dan user-nya dibuat oleh `make databases` di payment-platform.

`OTEL_EXPORTER_OTLP_ENDPOINT` adalah alamat penerima trace, misalnya `http://jaeger:4317`. Jika kosong, trace tidak dikirim, tetapi log tetap memuat `trace_id`.

```bash
make test
make lint
make vuln
docker build -t gateway-service .
```

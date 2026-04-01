# gateway-service

REST publik untuk merchant, halaman bayar, dan dashboard. Service ini juga menangani login, API key, dan rate limit.

Repository ini adalah bagian dari Payment Orchestration Gateway dan dipasang sebagai submodule di [payment-platform](https://github.com/shoelfikar/payment-platform), yang memuat cara menjalankan seluruh sistem.

> Service ini sedang dibangun. Yang sudah ada adalah API pembayaran untuk QRIS. Login, dashboard, dan rate limit belum ada.

## API

Tiap permintaan memakai API key di header `Authorization: Bearer <key>`. Key dibuat dan dicabut lewat perintah di bawah. Key hanya ditampilkan satu kali, dan database hanya menyimpan hash-nya.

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
| `amount_idr` | Bilangan bulat rupiah, 1 sampai 10.000.000 |
| `method` | `qris` |

Jawaban 201 memuat ID pembayaran, `checkout_url`, dan daftar percobaan. Arahkan pelanggan ke `checkout_url`.

`GET /v1/payments/{id}` mengembalikan bentuk yang sama dengan status terbaru.

### `Idempotency-Key`

Header ini wajib, dengan 1 sampai 255 karakter ASCII. Jika jawaban tidak sampai, kirim ulang permintaan yang sama persis dengan key yang sama.

| Keadaan | Jawaban |
|---|---|
| Permintaan pertama sudah selesai | Jawaban pertama, dengan header `Idempotent-Replayed: true` |
| Permintaan pertama masih diproses | 409 `request_in_progress` dengan `Retry-After` |
| Key dipakai untuk isi yang berbeda | 422 `idempotency_key_reused` |
| Pesanan sudah punya pembayaran dari key lain | 409 `order_reference_used` dengan `payment_id` |
| Tidak ada provider yang tersedia | 503 `providers_unavailable`. Kirim ulang dengan key yang sama |

Key disimpan 30 hari. Setelah itu, `order_reference` yang sama tetap ditolak, sehingga tidak ada pembayaran kedua.

### Status

| Status | Arti |
|---|---|
| `open` | Menunggu pembayaran |
| `paid` | Lunas |
| `expired` | Batas waktu habis. Uang yang datang terlambat tetap mengubahnya menjadi `paid` |

Percobaan berstatus `unknown` berarti jawaban provider tidak jelas. Itu bukan kegagalan, jadi jangan membuat pesanan baru karenanya.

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

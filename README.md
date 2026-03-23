# gateway-service

REST publik untuk merchant, halaman bayar, dan dashboard. Service ini juga menangani login, API key, dan rate limit.

Repository ini adalah bagian dari Payment Orchestration Gateway dan dipasang sebagai submodule di [payment-platform](https://github.com/shoelfikar/payment-platform), yang memuat cara menjalankan seluruh sistem.

> Service ini baru berisi kerangka. Yang sudah ada hanya `GET /healthz` di port 8080.

Nanti terhubung ke: gRPC ke `payment-service`.

```bash
make test
make lint
make vuln
docker build -t gateway-service .
```

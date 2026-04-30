package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	paymentv1 "github.com/shoelfikar/payment-shared/gen/payment/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
	"github.com/shoelfikar/payment-shared/kit/db"
	"github.com/shoelfikar/payment-shared/kit/rpc"
	"github.com/shoelfikar/payment-shared/kit/telemetry"
)

//go:embed migrations
var migrations embed.FS

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	flush, err := telemetry.Start(ctx, "gateway-service")
	if err != nil {
		log.Fatal(err)
	}
	defer flush()
	pool, err := db.Open(ctx, migrations)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()
	if len(os.Args) > 1 && os.Args[1] == "api-key" {
		out, err := apiKey(ctx, pool, os.Args[2:])
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(out)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "admin" {
		out, err := admins{pool}.command(ctx, os.Args[2:])
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(out)
		return
	}
	conn, err := rpc.Dial("payment-service:9090")
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close()
	providers, err := rpc.Dial("provider-service:9090")
	if err != nil {
		log.Fatal(err)
	}
	defer providers.Close()
	checkout := os.Getenv("CHECKOUT_URL")
	if checkout == "" {
		log.Fatal("CHECKOUT_URL is empty")
	}
	l, err := net.Listen("tcp", ":8080")
	if err != nil {
		log.Fatal(err)
	}
	if err := serve(ctx, l, &api{merchantOf: merchantOf(pool), admins: admins{pool}, payments: paymentv1.NewPaymentServiceClient(conn), providers: providerv1.NewProviderServiceClient(providers), checkoutURL: checkout}); err != nil {
		log.Fatal(err)
	}
}

// serve runs until ctx ends, then lets open requests finish.
func serve(ctx context.Context, l net.Listener, a *api) error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	a.routes(mux)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}

	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(l) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	// Docker kills the container ten seconds after it asks it to stop.
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		return err
	}
	if err := <-failed; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

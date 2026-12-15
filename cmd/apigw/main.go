package main

import (
	"context"
	"eduseal/internal/apigw/apiv1"
	"eduseal/internal/apigw/httpserver"
	"eduseal/internal/apigw/queue"
	"eduseal/internal/apigw/verifier"
	"eduseal/pkg/configuration"
	"eduseal/pkg/kv"
	"eduseal/pkg/logger"
	"eduseal/pkg/metric"
	"eduseal/pkg/trace"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const serviceName = "eduseal_apigw"

type service interface {
	Close(ctx context.Context) error
}

func main() {
	ctx := context.Background()

	services := make(map[string]service)

	cfg, err := configuration.New(configuration.APIGW, logger.NewSimple("Configuration"))
	if err != nil {
		panic(err)
	}

	log, err := logger.New(serviceName, cfg.Common.Log.FolderPath, cfg.Common.Production)
	if err != nil {
		panic(err)
	}

	tracer, err := trace.New(ctx, cfg, serviceName, log)
	if err != nil {
		panic(err)
	}

	meter, err := metric.New(ctx, cfg, serviceName, log)
	if err != nil {
		panic(err)
	}

	var verifierOptions []verifier.Option

	if revocation := cfg.APIGW.Verifier.Revocation; revocation.Enabled {
		verifierOptions = append(verifierOptions, verifier.WithRevocation(
			time.Duration(revocation.PollInterval)*time.Second,
			time.Duration(revocation.MaxAge)*time.Second,
		))
	}

	pdfVerifier, err := verifier.New(cfg.APIGW.Verifier.ValidationCertificatesPath, serviceName, cfg.APIGW.Verifier.MaxConcurrent, log, verifierOptions...)
	if err != nil {
		panic(err)
	}

	services["verifier"] = pdfVerifier

	kvClient, err := kv.New(ctx, cfg, tracer, log)
	services["kv"] = kvClient
	if err != nil {
		panic(err)
	}

	queueService, err := queue.New(ctx, kvClient, tracer, cfg, log.New("queue"))
	services["queue"] = queueService
	if err != nil {
		panic(err)
	}

	apiv1Client, err := apiv1.New(ctx, kvClient, pdfVerifier, queueService, tracer, meter, cfg, log)
	if err != nil {
		panic(err)
	}

	httpService, err := httpserver.New(ctx, cfg, apiv1Client, tracer, log)
	services["httpserver"] = httpService
	if err != nil {
		panic(err)
	}

	mainLog := log.New("main")

	termChan := make(chan os.Signal, 1)
	signal.Notify(termChan, syscall.SIGINT, syscall.SIGTERM)

	<-termChan

	mainLog.Info("HALTING SIGNAL!")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Map iteration order is random, so close the ordered services first:
	// the HTTP server so no new requests arrive, then the queue.
	for _, name := range []string{"httpserver", "queue"} {
		if svc, ok := services[name]; ok {
			mainLog.Info("Closing service", "service", name)

			if err := svc.Close(shutdownCtx); err != nil {
				mainLog.Error(err, "Service close", "service", name)
			}

			delete(services, name)
		}
	}

	// Close the remaining services in any order.
	for name, svc := range services {
		mainLog.Info("Closing service", "service", name)

		if err := svc.Close(shutdownCtx); err != nil {
			mainLog.Error(err, "Service close", "service", name)
		}
	}

	if err := tracer.Shutdown(shutdownCtx); err != nil {
		mainLog.Error(err, "Tracer shutdown")
	}

	mainLog.Info("Stopped")
}

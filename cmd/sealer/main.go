package main

import (
	"context"
	"eduseal/internal/sealer/hsm"
	"eduseal/internal/sealer/queue"
	"eduseal/internal/sealer/seal"
	"eduseal/pkg/configuration"
	"eduseal/pkg/logger"
	"eduseal/pkg/trace"
	"os"
	"os/signal"
	"syscall"
	"time"
)

type service interface {
	Close(ctx context.Context) error
}

func main() {
	ctx := context.Background()

	services := make(map[string]service)

	serviceName := os.Getenv("EDUSEAL_SERVICE_NAME")
	if serviceName == "" {
		serviceName = "eduseal_sealer"
	}

	cfg, err := configuration.New(configuration.Sealer, logger.NewSimple("configuration"))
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

	hsmClient, err := hsm.New(cfg, log)
	services["hsm"] = hsmClient
	if err != nil {
		panic(err)
	}

	sealClient := seal.New(cfg, hsmClient, log)

	queueService, err := queue.New(ctx, cfg, sealClient, hsmClient, serviceName, tracer, log)
	services["queue"] = queueService
	if err != nil {
		panic(err)
	}

	mainLog := log.New("main")

	runCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Run returns after runCtx is cancelled and the in-flight seal has finished,
	// so the services it uses are safe to close afterwards.
	runErr := queueService.Run(runCtx)
	if runErr != nil {
		mainLog.Error(runErr, "Queue run")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Map iteration order is random, so close in a fixed order:
	// the queue first, then the HSM it uses.
	for _, name := range []string{"queue", "hsm"} {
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

	// Last, so that the spans of the final seal are exported.
	if err := tracer.Shutdown(shutdownCtx); err != nil {
		mainLog.Error(err, "Tracer shutdown")
	}

	mainLog.Info("Stopped")

	if runErr != nil {
		panic(runErr)
	}
}

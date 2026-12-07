package apiv1

import (
	"context"
	"eduseal/internal/apigw/queue"
	"eduseal/internal/apigw/verifier"
	"eduseal/pkg/kv"
	"eduseal/pkg/logger"
	"eduseal/pkg/metric"
	"eduseal/pkg/model"
	"eduseal/pkg/trace"
)

//	@title		EduSeal API
//	@version	0.1.0
//	@BasePath	/api/v1

// Client holds the public api object
type Client struct {
	cfg      *model.Cfg
	queue    *queue.Service
	log      *logger.Log
	tracer   *trace.Client
	kv       *kv.Client
	metric   *metric.Client
	verifier *verifier.Client
}

// New creates a new instance of the public api
func New(ctx context.Context, kvClient *kv.Client, verifier *verifier.Client, queueService *queue.Service, tracer *trace.Client, metric *metric.Client, cfg *model.Cfg, log *logger.Log) (*Client, error) {
	c := &Client{
		cfg:      cfg,
		queue:    queueService,
		log:      log.New("apiv1"),
		tracer:   tracer,
		metric:   metric,
		kv:       kvClient,
		verifier: verifier,
	}

	c.log.Info("Started")

	return c, nil
}

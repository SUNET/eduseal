package apiv1

import (
	"context"
	"eduseal/pkg/model"
)

// Health return health for this service and dependencies
func (c *Client) Health(ctx context.Context) (*model.StatusReply, error) {
	ctx, span := c.tracer.Start(ctx, "apiv1:Health")
	defer span.End()

	probes := model.Probes{
		c.queue.Status(ctx),
		c.kv.Status(ctx),
	}

	return probes.Check("apigw"), nil
}

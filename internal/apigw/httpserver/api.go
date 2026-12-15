package httpserver

import (
	"context"
	"eduseal/internal/apigw/apiv1"
	"eduseal/pkg/model"
)

// Apiv1 interface
type Apiv1 interface {
	// eduSeal endpoints
	PDFSign(ctx context.Context, req *apiv1.PDFSignRequest) (*apiv1.PDFSignReply, error)
	PDFValidate(ctx context.Context, req *apiv1.PDFValidateRequest) (*apiv1.PDFValidateReply, error)
	PDFGetSigned(ctx context.Context, req *apiv1.PDFGetSignedRequest) (*apiv1.PDFGetSignedReply, error)

	// misc endpoints
	Health(ctx context.Context) (*model.StatusReply, error)
}

package grpcdatasource

import (
	"context"
	"errors"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// RPCTransport abstracts the transport protocol for RPC calls.
// Both gRPC and Connect implement this interface.
type RPCTransport interface {
	// Invoke dispatches a unary call against the remote service.
	//   - methodFullName is the gRPC-style procedure path "/package.Service/Method"
	//     (leading slash required). The gRPC transport passes it directly to
	//     grpc.ClientConnInterface.Invoke; the Connect transport appends it to
	//     the configured base URL.
	//   - input is a *PreWiredInputMessage (pre-encoded wire bytes) for the gRPC
	//     transport, or a *dynamicpb.Message populated by the caller for the
	//     Connect transport.
	//   - output must be a *dynamicpb.Message bound to the expected response
	//     descriptor; Invoke populates it on success.
	Invoke(ctx context.Context, methodFullName string, input, output any) error
}

// grpcTransport wraps grpc.ClientConnInterface to implement RPCTransport.
type grpcTransport struct {
	cc grpc.ClientConnInterface
}

// NewGRPCTransport creates an RPCTransport that delegates to a gRPC ClientConnInterface.
func NewGRPCTransport(cc grpc.ClientConnInterface) RPCTransport {
	return &grpcTransport{cc: cc}
}

func (t *grpcTransport) Invoke(ctx context.Context, method string, input, output any) error {
	if t.cc == nil {
		return errors.New("grpc transport: nil client connection")
	}
	m := callMetadataFrom(ctx)
	if m == nil {
		return t.cc.Invoke(ctx, method, input, output, grpc.ForceCodecV2(&connectCodec{}))
	}
	// Metadata carries the response's cache directives and tags.
	var header, trailer metadata.MD
	err := t.cc.Invoke(ctx, method, input, output, grpc.ForceCodecV2(&connectCodec{}), grpc.Header(&header), grpc.Trailer(&trailer))
	if err == nil {
		m.recordGRPC(header, trailer)
	}
	return err
}

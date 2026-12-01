package auth

import (
	"context"
	"errors"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	dbxv1 "dropboxlike/proto/dbx/v1"
)

type principalKey struct{}

// WithPrincipal returns ctx carrying p.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// FromContext returns the authenticated caller. Handlers behind the
// interceptors can rely on it being present.
func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// MustFromContext is FromContext for handlers that are always behind the
// interceptors; it returns an Unauthenticated error instead of panicking.
func MustFromContext(ctx context.Context) (Principal, error) {
	p, ok := FromContext(ctx)
	if !ok {
		return Principal{}, status.Error(codes.Unauthenticated, "not authenticated")
	}
	return p, nil
}

// publicService is reachable without an access token.
var publicService = "/" + dbxv1.AuthService_ServiceDesc.ServiceName + "/"

func (s *Signer) authenticate(ctx context.Context, method string) (context.Context, error) {
	if strings.HasPrefix(method, publicService) {
		return ctx, nil
	}
	md, _ := metadata.FromIncomingContext(ctx)
	vals := md.Get("authorization")
	if len(vals) != 1 {
		return nil, status.Error(codes.Unauthenticated, "missing bearer token")
	}
	token, ok := strings.CutPrefix(vals[0], "Bearer ")
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "missing bearer token")
	}
	p, err := s.Verify(token)
	if errors.Is(err, ErrRevoked) {
		return nil, status.Error(codes.Unauthenticated, "device has been signed out; log in again")
	}
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, "invalid or expired access token")
	}
	return WithPrincipal(ctx, p), nil
}

// UnaryInterceptor authenticates unary RPCs.
func (s *Signer) UnaryInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
	ctx, err := s.authenticate(ctx, info.FullMethod)
	if err != nil {
		return nil, err
	}
	return h(ctx, req)
}

// StreamInterceptor authenticates streaming RPCs.
func (s *Signer) StreamInterceptor(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
	ctx, err := s.authenticate(ss.Context(), info.FullMethod)
	if err != nil {
		return err
	}
	return h(srv, &wrappedStream{ServerStream: ss, ctx: ctx})
}

type wrappedStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (w *wrappedStream) Context() context.Context { return w.ctx }

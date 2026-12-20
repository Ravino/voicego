package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"unicode/utf8"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// maxErrorMessageBytes bounds error strings returned to the host on the wire and
// in logs (ADR-0007 §2.10: ≤ 1 KiB). ASCII text plus " (truncated)".
const maxErrorMessageBytes = 1024

const truncationSuffix = "...(truncated)"

// truncateErrorMessage bounds msg to maxErrorMessageBytes without splitting a
// UTF-8 rune.
func truncateErrorMessage(msg string) string {
	if len(msg) <= maxErrorMessageBytes {
		return msg
	}
	limit := maxErrorMessageBytes - len(truncationSuffix)
	for limit > 0 && !utf8.RuneStart(msg[limit]) {
		limit--
	}
	return msg[:limit] + truncationSuffix
}

// truncatedError wraps a non-status error whose message was too long, preserving
// errors.Is/As while bounding what gRPC serialises (gRPC turns a non-status error
// into codes.Unknown using err.Error()).
type truncatedError struct {
	err error
	msg string
}

func (e *truncatedError) Error() string { return e.msg }
func (e *truncatedError) Unwrap() error { return e.err }

// normalizeRPCError maps SDK/handler errors to the wires contract (ADR-0007
// §2.8, §2.10):
//
//   - context.Canceled / host-cancel → codes.Canceled
//   - context.DeadlineExceeded → codes.DeadlineExceeded
//   - an existing gRPC status is preserved (code + details), message bounded
//   - any other error keeps its identity (errors.Is/As) with a bounded message
//
// Messages longer than maxErrorMessageBytes are truncated.
func normalizeRPCError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return status.Error(codes.Canceled, truncateErrorMessage(err.Error()))
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return status.Error(codes.DeadlineExceeded, truncateErrorMessage(err.Error()))
	}
	if st, ok := status.FromError(err); ok {
		msg := truncateErrorMessage(st.Message())
		if msg == st.Message() {
			return err
		}
		sp := st.Proto()
		sp.Message = msg
		return status.FromProto(sp).Err()
	}
	if len(err.Error()) > maxErrorMessageBytes {
		return &truncatedError{err: err, msg: truncateErrorMessage(err.Error())}
	}
	return err
}

// logPanic records a recovered RPC panic with its stack at ERROR.
func logPanic(log *slog.Logger, method string, r any) {
	if log == nil {
		log = defaultLogger()
	}
	log.Error("engine RPC handler panicked",
		"method", method,
		"panic", fmt.Sprint(r),
		"stack", string(debug.Stack()))
}

// panicStatus builds the codes.Internal error returned to the host after a
// recovered handler panic.
func panicStatus(method string, r any) error {
	return status.Error(codes.Internal,
		truncateErrorMessage(fmt.Sprintf("engine panic in %s: %v", method, r)))
}

// unaryRecoveryInterceptor recovers panics from Route A unary handlers and
// normalises handler errors before they reach the wire.
func unaryRecoveryInterceptor(log *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
		defer func() {
			if r := recover(); r != nil {
				logPanic(log, info.FullMethod, r)
				resp = nil
				err = panicStatus(info.FullMethod, r)
				return
			}
			err = normalizeRPCError(err)
		}()
		return handler(ctx, req)
	}
}

// streamRecoveryInterceptor recovers panics from Route A streaming handlers and
// normalises handler errors; a panic terminates the stream with codes.Internal
// rather than crashing the plugin process.
func streamRecoveryInterceptor(log *slog.Logger) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
		defer func() {
			if r := recover(); r != nil {
				logPanic(log, info.FullMethod, r)
				err = panicStatus(info.FullMethod, r)
				return
			}
			err = normalizeRPCError(err)
		}()
		return handler(srv, ss)
	}
}

// serverOptions returns the SDK's gRPC server options: the caller/go-plugin
// options plus panic-recovery/error-normalisation interceptors (both Route A
// EngineServiceServer served by Serve and Route B Adapt benefit).
func serverOptions(base []grpc.ServerOption, log *slog.Logger) []grpc.ServerOption {
	opts := make([]grpc.ServerOption, 0, len(base)+2)
	opts = append(opts, base...)
	opts = append(opts,
		grpc.UnaryInterceptor(unaryRecoveryInterceptor(log)),
		grpc.StreamInterceptor(streamRecoveryInterceptor(log)),
	)
	return opts
}

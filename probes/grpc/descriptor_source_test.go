// Copyright 2026 The Cloudprober Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package grpc

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	configpb "github.com/cloudprober/cloudprober/probes/grpc/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	rpb "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// syntheticReflectionServer serves a proto graph where svc.proto imports
// dep.proto, dep.proto imports well-known types (intentionally omitted so the
// client exercises GlobalFiles fallback), and extra.proto is unimported and
// resolved on demand for google.protobuf.Any payloads.
type syntheticReflectionServer struct {
	rpb.UnimplementedServerReflectionServer
	filesByName   map[string][]byte
	filesBySymbol map[string][]byte
	services      []string
	errCodeZero   atomic.Bool
}

func (s *syntheticReflectionServer) ServerReflectionInfo(stream rpb.ServerReflection_ServerReflectionInfoServer) error {
	for {
		req, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if s.errCodeZero.Load() {
			_ = stream.Send(&rpb.ServerReflectionResponse{
				MessageResponse: &rpb.ServerReflectionResponse_ErrorResponse{
					ErrorResponse: &rpb.ErrorResponse{ErrorCode: 0, ErrorMessage: "zero code error"},
				},
			})
			continue
		}
		switch r := req.MessageRequest.(type) {
		case *rpb.ServerReflectionRequest_ListServices:
			var svcs []*rpb.ServiceResponse
			for _, name := range s.services {
				svcs = append(svcs, &rpb.ServiceResponse{Name: name})
			}
			_ = stream.Send(&rpb.ServerReflectionResponse{
				MessageResponse: &rpb.ServerReflectionResponse_ListServicesResponse{
					ListServicesResponse: &rpb.ListServiceResponse{Service: svcs},
				},
			})
		case *rpb.ServerReflectionRequest_FileContainingSymbol:
			raw, ok := s.filesBySymbol[r.FileContainingSymbol]
			if !ok {
				_ = stream.Send(&rpb.ServerReflectionResponse{
					MessageResponse: &rpb.ServerReflectionResponse_ErrorResponse{
						ErrorResponse: &rpb.ErrorResponse{
							ErrorCode:    int32(codes.NotFound),
							ErrorMessage: "symbol not found: " + r.FileContainingSymbol,
						},
					},
				})
				continue
			}
			_ = stream.Send(&rpb.ServerReflectionResponse{
				MessageResponse: &rpb.ServerReflectionResponse_FileDescriptorResponse{
					FileDescriptorResponse: &rpb.FileDescriptorResponse{FileDescriptorProto: [][]byte{raw}},
				},
			})
		case *rpb.ServerReflectionRequest_FileByFilename:
			raw, ok := s.filesByName[r.FileByFilename]
			if !ok {
				_ = stream.Send(&rpb.ServerReflectionResponse{
					MessageResponse: &rpb.ServerReflectionResponse_ErrorResponse{
						ErrorResponse: &rpb.ErrorResponse{
							ErrorCode:    int32(codes.NotFound),
							ErrorMessage: "file not found: " + r.FileByFilename,
						},
					},
				})
				continue
			}
			_ = stream.Send(&rpb.ServerReflectionResponse{
				MessageResponse: &rpb.ServerReflectionResponse_FileDescriptorResponse{
					FileDescriptorResponse: &rpb.FileDescriptorResponse{FileDescriptorProto: [][]byte{raw}},
				},
			})
		}
	}
}

func makeSyntheticFileDescriptors(t *testing.T) (*descriptorpb.FileDescriptorProto, *descriptorpb.FileDescriptorProto, *descriptorpb.FileDescriptorProto) {
	t.Helper()
	depFDP := &descriptorpb.FileDescriptorProto{
		Name:       proto.String("dep.proto"),
		Package:    proto.String("testpkg"),
		Syntax:     proto.String("proto3"),
		Dependency: []string{"google/protobuf/timestamp.proto", "google/protobuf/any.proto"},
		EnumType: []*descriptorpb.EnumDescriptorProto{
			{
				Name: proto.String("Kind"),
				Value: []*descriptorpb.EnumValueDescriptorProto{
					{Name: proto.String("KIND_UNSPECIFIED"), Number: proto.Int32(0)},
				},
			},
		},
		MessageType: []*descriptorpb.DescriptorProto{
			{
				Name: proto.String("Payload"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{
						Name:       proto.String("text"),
						Number:     proto.Int32(1),
						Label:      descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
						Type:       descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
						JsonName:   proto.String("text"),
						OneofIndex: proto.Int32(0),
					},
					{
						Name:     proto.String("ts"),
						Number:   proto.Int32(2),
						Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
						Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
						TypeName: proto.String(".google.protobuf.Timestamp"),
						JsonName: proto.String("ts"),
					},
					{
						Name:     proto.String("detail"),
						Number:   proto.Int32(3),
						Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
						Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
						TypeName: proto.String(".google.protobuf.Any"),
						JsonName: proto.String("detail"),
					},
				},
				OneofDecl: []*descriptorpb.OneofDescriptorProto{
					{Name: proto.String("choice")},
				},
			},
		},
	}

	svcFDP := &descriptorpb.FileDescriptorProto{
		Name:       proto.String("svc.proto"),
		Package:    proto.String("testpkg"),
		Syntax:     proto.String("proto3"),
		Dependency: []string{"dep.proto"},
		Service: []*descriptorpb.ServiceDescriptorProto{
			{
				Name: proto.String("StreamSvc"),
				Method: []*descriptorpb.MethodDescriptorProto{
					{
						Name:            proto.String("StreamEcho"),
						InputType:       proto.String(".testpkg.Payload"),
						OutputType:      proto.String(".testpkg.Payload"),
						ServerStreaming: proto.Bool(true),
					},
					{
						Name:            proto.String("StreamFail"),
						InputType:       proto.String(".testpkg.Payload"),
						OutputType:      proto.String(".testpkg.Payload"),
						ServerStreaming: proto.Bool(true),
					},
					{
						Name:            proto.String("ClientCollect"),
						InputType:       proto.String(".testpkg.Payload"),
						OutputType:      proto.String(".testpkg.Payload"),
						ClientStreaming: proto.Bool(true),
					},
					{
						Name:            proto.String("BidiEcho"),
						InputType:       proto.String(".testpkg.Payload"),
						OutputType:      proto.String(".testpkg.Payload"),
						ClientStreaming: proto.Bool(true),
						ServerStreaming: proto.Bool(true),
					},
				},
			},
		},
	}

	// extra.proto is intentionally NOT imported by svc.proto or dep.proto,
	// exercising on-demand Any resolution via server reflection.
	extraFDP := &descriptorpb.FileDescriptorProto{
		Name:    proto.String("extra.proto"),
		Package: proto.String("extra"),
		Syntax:  proto.String("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{
			{
				Name: proto.String("Note"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{
						Name:     proto.String("msg"),
						Number:   proto.Int32(1),
						Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
						Type:     descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
						JsonName: proto.String("msg"),
					},
				},
			},
		},
	}
	return depFDP, svcFDP, extraFDP
}

func TestReflectionTransitiveDepsAndStreamingRPC(t *testing.T) {
	depFDP, svcFDP, extraFDP := makeSyntheticFileDescriptors(t)
	depBytes, err := proto.Marshal(depFDP)
	require.NoError(t, err)
	svcBytes, err := proto.Marshal(svcFDP)
	require.NoError(t, err)
	extraBytes, err := proto.Marshal(extraFDP)
	require.NoError(t, err)

	srvFiles, err := protodesc.NewFiles(&descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{
			protodesc.ToFileDescriptorProto(timestamppb.File_google_protobuf_timestamp_proto),
			protodesc.ToFileDescriptorProto(anypb.File_google_protobuf_any_proto),
			depFDP,
			svcFDP,
			extraFDP,
		},
	})
	require.NoError(t, err)
	payloadDesc, err := srvFiles.FindDescriptorByName("testpkg.Payload")
	require.NoError(t, err)
	payloadMD := payloadDesc.(protoreflect.MessageDescriptor)
	textFD := payloadMD.Fields().ByName("text")

	reflSrv := &syntheticReflectionServer{
		filesByName: map[string][]byte{
			"dep.proto":   depBytes,
			"svc.proto":   svcBytes,
			"extra.proto": extraBytes,
		},
		filesBySymbol: map[string][]byte{
			"testpkg.StreamSvc":               svcBytes,
			"testpkg.StreamSvc.StreamEcho":    svcBytes,
			"testpkg.StreamSvc.StreamFail":    svcBytes,
			"testpkg.StreamSvc.ClientCollect": svcBytes,
			"testpkg.StreamSvc.BidiEcho":      svcBytes,
			"testpkg.Payload":                 depBytes,
			"extra.Note":                      extraBytes,
		},
		services: []string{"testpkg.StreamSvc"},
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcSrv := grpc.NewServer()
	rpb.RegisterServerReflectionServer(grpcSrv, reflSrv)

	// Register dynamic server-streaming, client-streaming, and bidi handlers.
	grpcSrv.RegisterService(&grpc.ServiceDesc{
		ServiceName: "testpkg.StreamSvc",
		HandlerType: (*any)(nil),
		Streams: []grpc.StreamDesc{
			{
				StreamName:    "StreamEcho",
				ServerStreams: true,
				Handler: func(_ any, stream grpc.ServerStream) error {
					msg := dynamicpb.NewMessage(payloadMD)
					if err := stream.RecvMsg(msg); err != nil {
						return err
					}
					if err := stream.SendMsg(msg); err != nil {
						return err
					}
					return stream.SendMsg(msg)
				},
			},
			{
				StreamName:    "StreamFail",
				ServerStreams: true,
				Handler: func(_ any, _ grpc.ServerStream) error {
					return status.Error(codes.Unavailable, "backend down")
				},
			},
			{
				StreamName:    "ClientCollect",
				ClientStreams: true,
				Handler: func(_ any, stream grpc.ServerStream) error {
					var parts []string
					for {
						msg := dynamicpb.NewMessage(payloadMD)
						err := stream.RecvMsg(msg)
						if errors.Is(err, io.EOF) {
							break
						}
						if err != nil {
							return err
						}
						parts = append(parts, msg.Get(textFD).String())
					}
					out := dynamicpb.NewMessage(payloadMD)
					if len(parts) > 0 {
						out.Set(textFD, protoreflect.ValueOfString(strings.Join(parts, ",")))
					}
					return stream.SendMsg(out)
				},
			},
			{
				StreamName:    "BidiEcho",
				ClientStreams: true,
				ServerStreams: true,
				Handler: func(_ any, stream grpc.ServerStream) error {
					for {
						msg := dynamicpb.NewMessage(payloadMD)
						err := stream.RecvMsg(msg)
						if errors.Is(err, io.EOF) {
							return nil
						}
						if err != nil {
							return err
						}
						if err := stream.SendMsg(msg); err != nil {
							return err
						}
					}
				},
			},
		},
	}, new(any))

	go grpcSrv.Serve(ln)
	defer grpcSrv.Stop()

	conn, err := grpc.DialContext(context.Background(), ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()

	p := &Probe{}
	ctx := context.Background()

	// Exercise transitive dep resolution (svc.proto -> dep.proto -> timestamp.proto &
	// any.proto via GlobalFiles), WKT Timestamp JSON round-tripping, on-demand Any
	// resolution for unimported extra.Note, and NDJSON server-streaming output.
	inJSON := `{"text":"hi","ts":"2020-01-01T00:00:00Z","detail":{"@type":"type.googleapis.com/extra.Note","msg":"hello"}}`
	resp, err := p.genericRequest(ctx, conn, &configpb.GenericRequest{
		RequestType: &configpb.GenericRequest_CallServiceMethod{
			CallServiceMethod: "testpkg.StreamSvc.StreamEcho",
		},
		Body: proto.String(inJSON),
	})
	require.NoError(t, err)
	assert.Equal(t, response(inJSON+"\n"+inJSON), resp)

	// Multiple JSON objects on a non-client-streaming RPC must fail cleanly.
	_, err = p.genericRequest(ctx, conn, &configpb.GenericRequest{
		RequestType: &configpb.GenericRequest_CallServiceMethod{
			CallServiceMethod: "testpkg.StreamSvc.StreamEcho",
		},
		Body: proto.String(`{"text":"a"}{"text":"b"}`),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "error parsing request body")

	// Multi-message client-streaming RPC.
	resp, err = p.genericRequest(ctx, conn, &configpb.GenericRequest{
		RequestType: &configpb.GenericRequest_CallServiceMethod{
			CallServiceMethod: "testpkg.StreamSvc.ClientCollect",
		},
		Body: proto.String(`{"text":"a"}{"text":"b"}`),
	})
	require.NoError(t, err)
	assert.Equal(t, response(`{"text":"a,b"}`), resp)

	// Empty body on client-streaming RPC sends 0 messages.
	resp, err = p.genericRequest(ctx, conn, &configpb.GenericRequest{
		RequestType: &configpb.GenericRequest_CallServiceMethod{
			CallServiceMethod: "testpkg.StreamSvc.ClientCollect",
		},
	})
	require.NoError(t, err)
	assert.Equal(t, response(`{}`), resp)

	// Multi-message bidi-streaming RPC with concurrent send/recv.
	resp, err = p.genericRequest(ctx, conn, &configpb.GenericRequest{
		RequestType: &configpb.GenericRequest_CallServiceMethod{
			CallServiceMethod: "testpkg.StreamSvc.BidiEcho",
		},
		Body: proto.String(`{"text":"a"}{"text":"b"}`),
	})
	require.NoError(t, err)
	assert.Equal(t, response("{\"text\":\"a\"}\n{\"text\":\"b\"}"), resp)

	// Exercise streaming RPC error and verify status.Code(err) is preserved for dropConn.
	_, err = p.genericRequest(ctx, conn, &configpb.GenericRequest{
		RequestType: &configpb.GenericRequest_CallServiceMethod{
			CallServiceMethod: "testpkg.StreamSvc.StreamFail",
		},
		Body: proto.String(`{"text":"hi"}`),
	})
	require.Error(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(err))

	// Exercise reflection ErrorResponse with ErrorCode == 0 (must still return non-nil error).
	reflSrv.errCodeZero.Store(true)
	_, err = p.genericRequest(ctx, conn, &configpb.GenericRequest{
		RequestType: &configpb.GenericRequest_ListServices{ListServices: true},
	})
	require.Error(t, err)
	assert.Equal(t, codes.Unknown, status.Code(err))
}

func TestFileDescriptorSourceAndDescribeAndResolver(t *testing.T) {
	depFDP, svcFDP, _ := makeSyntheticFileDescriptors(t)
	// Include duplicate depFDP and omit well-known types to test deduplication
	// and GlobalFiles fallback.
	fdsBytes, err := proto.Marshal(&descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{depFDP, depFDP, svcFDP},
	})
	require.NoError(t, err)

	tmpDir := t.TempDir()
	protosetPath := filepath.Join(tmpDir, "dup.protoset")
	require.NoError(t, os.WriteFile(protosetPath, fdsBytes, 0o600))

	src, err := newFileDescriptorSource(protosetPath)
	require.NoError(t, err)

	svcs, err := src.ListServices(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"testpkg.StreamSvc"}, svcs)

	// Test compositeResolver primary lookup and GlobalTypes fallback.
	res := src.Resolver(context.Background())
	mt, err := res.FindMessageByName("testpkg.Payload")
	require.NoError(t, err)
	assert.Equal(t, protoreflect.FullName("testpkg.Payload"), mt.Descriptor().FullName())

	mt, err = res.FindMessageByURL("type.googleapis.com/testpkg.Payload")
	require.NoError(t, err)
	assert.Equal(t, protoreflect.FullName("testpkg.Payload"), mt.Descriptor().FullName())

	// GlobalTypes fallback (not in primary dynamicpb.Types, or well-known type).
	emptyRes := compositeResolver{}
	mt, err = emptyRes.FindMessageByName("google.protobuf.Timestamp")
	require.NoError(t, err)
	assert.Equal(t, protoreflect.FullName("google.protobuf.Timestamp"), mt.Descriptor().FullName())

	mt, err = emptyRes.FindMessageByURL("type.googleapis.com/google.protobuf.Timestamp")
	require.NoError(t, err)
	assert.Equal(t, protoreflect.FullName("google.protobuf.Timestamp"), mt.Descriptor().FullName())

	_, err = res.FindExtensionByName("testpkg.nonexistent")
	assert.Error(t, err)
	_, err = res.FindExtensionByNumber("testpkg.Payload", 999)
	assert.Error(t, err)

	// Test describeDescriptor across all supported descriptor kinds.
	svcDesc, err := src.FindSymbol(context.Background(), "testpkg.StreamSvc")
	require.NoError(t, err)
	out, err := describeDescriptor(svcDesc)
	require.NoError(t, err)
	assert.Contains(t, out, `name:"StreamSvc"`)

	methodDesc, err := src.FindSymbol(context.Background(), "testpkg.StreamSvc.StreamEcho")
	require.NoError(t, err)
	out, err = describeDescriptor(methodDesc)
	require.NoError(t, err)
	assert.Contains(t, out, `name:"StreamEcho"`)

	msgDesc, err := src.FindSymbol(context.Background(), "testpkg.Payload")
	require.NoError(t, err)
	out, err = describeDescriptor(msgDesc)
	require.NoError(t, err)
	assert.Contains(t, out, `name:"Payload"`)

	md := msgDesc.(protoreflect.MessageDescriptor)
	out, err = describeDescriptor(md.Fields().Get(0))
	require.NoError(t, err)
	assert.Contains(t, out, `name:"text"`)

	out, err = describeDescriptor(md.Oneofs().Get(0))
	require.NoError(t, err)
	assert.Contains(t, out, `name:"choice"`)

	enumDesc, err := src.FindSymbol(context.Background(), "testpkg.Kind")
	require.NoError(t, err)
	out, err = describeDescriptor(enumDesc)
	require.NoError(t, err)
	assert.Contains(t, out, `name:"Kind"`)

	out, err = describeDescriptor(enumDesc.(protoreflect.EnumDescriptor).Values().Get(0))
	require.NoError(t, err)
	assert.Contains(t, out, `name:"KIND_UNSPECIFIED"`)

	out, err = describeDescriptor(svcDesc.ParentFile())
	require.NoError(t, err)
	assert.Contains(t, out, `name:"svc.proto"`)

	// Error cases for newFileDescriptorSource.
	_, err = newFileDescriptorSource(filepath.Join(tmpDir, "missing.protoset"))
	assert.Error(t, err)
	badPath := filepath.Join(tmpDir, "bad.protoset")
	require.NoError(t, os.WriteFile(badPath, []byte("not-a-protobuf"), 0o600))
	_, err = newFileDescriptorSource(badPath)
	assert.Error(t, err)
}

func TestBlockingDial(t *testing.T) {
	// 1. Fast-fail on TLS handshake error (self-signed server cert, strict client TLS).
	cert := selfSignedTLSCert(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcSrv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{cert},
	})))
	go grpcSrv.Serve(ln)
	defer grpcSrv.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = blockingDial(ctx, "tcp", ln.Addr().String(), credentials.NewClientTLSFromCert(nil, "example.com"))
	require.Error(t, err)
	assert.NotErrorIs(t, err, context.DeadlineExceeded)

	// 2. Nil creds defaults to insecure and succeeds against plaintext server.
	plainLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	plainSrv := grpc.NewServer()
	go plainSrv.Serve(plainLn)
	defer plainSrv.Stop()

	conn, err := blockingDial(ctx, "tcp", plainLn.Addr().String(), nil)
	require.NoError(t, err)
	conn.Close()

	// 3. Cancelled context returns context error immediately.
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	_, err = blockingDial(canceledCtx, "tcp", plainLn.Addr().String(), nil)
	assert.Error(t, err)

	// 4. errSignalingCreds.Clone preserves wrapper.
	orig := &errSignalingCreds{TransportCredentials: insecure.NewCredentials(), writeErr: func(error) {}}
	cloned := orig.Clone()
	_, ok := cloned.(*errSignalingCreds)
	assert.True(t, ok)
}

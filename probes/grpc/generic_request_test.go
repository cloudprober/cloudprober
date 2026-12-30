// Copyright 2023 The Cloudprober Authors.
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
	"net"
	"os"
	"strings"
	"testing"
	"time"

	spb "github.com/cloudprober/cloudprober/internal/servers/grpc/proto"
	configpb "github.com/cloudprober/cloudprober/probes/grpc/proto"
	"github.com/cloudprober/cloudprober/probes/options"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/reflection"
	rpb "google.golang.org/grpc/reflection/grpc_reflection_v1"
	rpbalpha "google.golang.org/grpc/reflection/grpc_reflection_v1alpha"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestGenericRequest(t *testing.T) {
	addr, err := globalGRPCServer(50 * time.Millisecond)
	assert.NoError(t, err, "Error starting global gRPC server")

	conn, err := grpc.DialContext(context.Background(), addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	assert.NoError(t, err, "Error connecting to global gRPC server")
	defer conn.Close()

	tests := []struct {
		name        string
		req         *configpb.GenericRequest
		env         map[string]string
		wantResp    string
		wantInitErr bool
		wantErr     bool
	}{
		{
			name: "list_services",
			req: &configpb.GenericRequest{
				RequestType: &configpb.GenericRequest_ListServices{
					ListServices: true,
				},
			},
			wantResp: strings.Join([]string{
				"cloudprober.servers.grpc.Prober",
				"grpc.reflection.v1.ServerReflection",
				"grpc.reflection.v1alpha.ServerReflection",
			}, ","),
		},
		{
			name: "list_service_methods",
			req: &configpb.GenericRequest{
				RequestType: &configpb.GenericRequest_ListServiceMethods{
					ListServiceMethods: "cloudprober.servers.grpc.Prober",
				},
			},
			wantResp: strings.Join([]string{
				"cloudprober.servers.grpc.Prober.BlobRead",
				"cloudprober.servers.grpc.Prober.BlobWrite",
				"cloudprober.servers.grpc.Prober.Echo",
				"cloudprober.servers.grpc.Prober.ServerStatus",
			}, ","),
		},
		{
			name: "desc_service_method",
			req: &configpb.GenericRequest{
				RequestType: &configpb.GenericRequest_DescribeServiceMethod{
					DescribeServiceMethod: "cloudprober.servers.grpc.Prober.Echo",
				},
			},
			wantResp: "name:\"Echo\" input_type:\".cloudprober.servers.grpc.EchoMessage\" output_type:\".cloudprober.servers.grpc.EchoMessage\" options:{}",
		},
		{
			name: "call_service_method",
			req: &configpb.GenericRequest{
				RequestType: &configpb.GenericRequest_CallServiceMethod{
					CallServiceMethod: "cloudprober.servers.grpc.Prober.Echo",
				},
				Body: proto.String("{\"blob\": \"test\"}"),
			},
			wantResp: "{\"blob\":\"test\"}",
		},
		{
			name: "call_service_method_empty_body",
			req: &configpb.GenericRequest{
				RequestType: &configpb.GenericRequest_CallServiceMethod{
					CallServiceMethod: "cloudprober.servers.grpc.Prober.Echo",
				},
			},
			wantResp: "{}",
		},
		{
			name: "call_service_method_protoset",
			req: &configpb.GenericRequest{
				ProtosetFile: proto.String("testdata/grpc_server.protoset"),
				RequestType: &configpb.GenericRequest_CallServiceMethod{
					CallServiceMethod: "cloudprober.servers.grpc.Prober.Echo",
				},
				Body: proto.String("{\"blob\": \"test\"}"),
			},
			wantResp: "{\"blob\":\"test\"}",
		},
		{
			name: "call_service_method_slash_syntax",
			req: &configpb.GenericRequest{
				RequestType: &configpb.GenericRequest_CallServiceMethod{
					CallServiceMethod: "cloudprober.servers.grpc.Prober/Echo",
				},
				Body: proto.String("{\"blob\": \"test\"}"),
			},
			wantResp: "{\"blob\":\"test\"}",
		},
		{
			name: "call_service_method_body_file",
			req: &configpb.GenericRequest{
				RequestType: &configpb.GenericRequest_CallServiceMethod{
					CallServiceMethod: "cloudprober.servers.grpc.Prober.Echo",
				},
				BodyFile: proto.String("testdata/echo_request_body.txt"),
			},
			wantResp: "{\"blob\":\"test\"}",
		},
		{
			name: "call_service_method_body_file_with_env",
			req: &configpb.GenericRequest{
				RequestType: &configpb.GenericRequest_CallServiceMethod{
					CallServiceMethod: "cloudprober.servers.grpc.Prober.Echo",
				},
				BodyFile:              proto.String("testdata/echo_request_body_env.txt"),
				BodyFileSubstituteEnv: proto.Bool(true),
			},
			env: map[string]string{
				"TESTBLOB": "testblob",
			},
			wantResp: "{\"blob\":\"testblob\"}",
		},
		{
			name: "call_service_method_body_file_error",
			req: &configpb.GenericRequest{
				RequestType: &configpb.GenericRequest_CallServiceMethod{
					CallServiceMethod: "cloudprober.servers.grpc.Prober.Echo",
				},
				Body:     proto.String("{\"blob\": \"test\"}"),
				BodyFile: proto.String("testdata/echo_request_body.txt"),
			},
			wantInitErr: true,
		},
		{
			name: "call_service_method_error",
			req: &configpb.GenericRequest{
				RequestType: &configpb.GenericRequest_CallServiceMethod{
					CallServiceMethod: "cloudprober.servers.grpc.Prober.Echo",
				},
				Body: proto.String("{\"blob2\": \"test\"}"),
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.env != nil {
				for k, v := range tt.env {
					defer os.Unsetenv(k)
					os.Setenv(k, v)
				}
			}
			p := &Probe{}

			opts := options.DefaultOptions()
			opts.ProbeConf = &configpb.ProbeConf{
				Method:  configpb.ProbeConf_GENERIC.Enum(),
				Request: tt.req,
			}
			if err := p.Init("test", opts); err != nil {
				if !tt.wantInitErr {
					t.Fatalf("unexpected init error: %v", err)
				}
				return
			}

			resp, err := p.genericRequest(context.Background(), conn, p.c.GetRequest())
			if (err != nil) != tt.wantErr {
				t.Errorf("Probe.genericRequest() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			assert.Equal(t, response(tt.wantResp), resp, "gRPC request: %v", p.c.GetRequest())
		})
	}
}

func TestInitDescriptorSource(t *testing.T) {
	tests := []struct {
		name    string
		request *configpb.GenericRequest
		wantErr bool
	}{
		{
			name: "list_services",
			request: &configpb.GenericRequest{
				ProtosetFile: proto.String("testdata/grpc_server.protoset"),
				RequestType: &configpb.GenericRequest_ListServices{
					ListServices: true,
				},
			},
			wantErr: true,
		},
		{
			name: "list_service_methods",
			request: &configpb.GenericRequest{
				ProtosetFile: proto.String("testdata/grpc_server.protoset"),
				RequestType: &configpb.GenericRequest_ListServiceMethods{
					ListServiceMethods: "cloudprober.servers.grpc.Prober",
				},
			},
			wantErr: true,
		},
		{
			name: "describe_service_method",
			request: &configpb.GenericRequest{
				ProtosetFile: proto.String("testdata/grpc_server.protoset"),
				RequestType: &configpb.GenericRequest_DescribeServiceMethod{
					DescribeServiceMethod: "cloudprober.servers.grpc.Prober.Echo",
				},
			},
			wantErr: true,
		},
		{
			name: "call_service_method",
			request: &configpb.GenericRequest{
				ProtosetFile: proto.String("testdata/grpc_server.protoset"),
				RequestType: &configpb.GenericRequest_CallServiceMethod{
					CallServiceMethod: "cloudprober.servers.grpc.Prober.Echo",
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Probe{}
			p.c = &configpb.ProbeConf{
				Request: tt.request,
			}
			if err := p.initDescriptorSource(); (err != nil) != tt.wantErr {
				t.Errorf("Probe.initDescriptorSource() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.request.GetCallServiceMethod() != "" {
				assert.NotNil(t, p.descSrc)
				desc, err := p.descSrc.FindSymbol(context.Background(), tt.request.GetCallServiceMethod())
				assert.NoError(t, err)
				assert.Equal(t, "cloudprober.servers.grpc", string(desc.ParentFile().Package()))
			}
		})
	}
}

func TestReflectionV1AlphaFallback(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen error: %v", err)
	}
	grpcSrv := grpc.NewServer()
	spb.RegisterProberServer(grpcSrv, &testServer{msg: make([]byte, 16)})
	// Register only v1alpha reflection (no v1) to exercise the Unimplemented fallback.
	rpbalpha.RegisterServerReflectionServer(grpcSrv, reflection.NewServer(reflection.ServerOptions{Services: grpcSrv}))
	go grpcSrv.Serve(ln)
	defer grpcSrv.Stop()

	conn, err := grpc.DialContext(context.Background(), ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("DialContext error: %v", err)
	}
	defer conn.Close()

	p := &Probe{}
	req := &configpb.GenericRequest{
		RequestType: &configpb.GenericRequest_CallServiceMethod{
			CallServiceMethod: "cloudprober.servers.grpc.Prober.Echo",
		},
		Body: proto.String(`{"blob":"test"}`),
	}
	resp, err := p.genericRequest(context.Background(), conn, req)
	assert.NoError(t, err)
	assert.Equal(t, response(`{"blob":"test"}`), resp)

	listResp, err := p.genericRequest(context.Background(), conn, &configpb.GenericRequest{
		RequestType: &configpb.GenericRequest_ListServices{ListServices: true},
	})
	assert.NoError(t, err)
	assert.Equal(t, response("cloudprober.servers.grpc.Prober,grpc.reflection.v1alpha.ServerReflection"), listResp)
}

type unavailableV1ReflectionServer struct {
	rpb.UnimplementedServerReflectionServer
}

func (unavailableV1ReflectionServer) ServerReflectionInfo(rpb.ServerReflection_ServerReflectionInfoServer) error {
	return status.Error(codes.Unavailable, "v1 stream closed without status")
}

func TestReflectionV1AlphaFallbackOnUnavailable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen error: %v", err)
	}
	grpcSrv := grpc.NewServer()
	spb.RegisterProberServer(grpcSrv, &testServer{msg: make([]byte, 16)})
	rpb.RegisterServerReflectionServer(grpcSrv, unavailableV1ReflectionServer{})
	rpbalpha.RegisterServerReflectionServer(grpcSrv, reflection.NewServer(reflection.ServerOptions{Services: grpcSrv}))
	go grpcSrv.Serve(ln)
	defer grpcSrv.Stop()

	conn, err := grpc.DialContext(context.Background(), ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("DialContext error: %v", err)
	}
	defer conn.Close()

	p := &Probe{}
	resp, err := p.genericRequest(context.Background(), conn, &configpb.GenericRequest{
		RequestType: &configpb.GenericRequest_CallServiceMethod{
			CallServiceMethod: "cloudprober.servers.grpc.Prober.Echo",
		},
		Body: proto.String(`{"blob":"test"}`),
	})
	assert.NoError(t, err)
	assert.Equal(t, response(`{"blob":"test"}`), resp)
}

func TestGenericRequestErrors(t *testing.T) {
	addr, err := globalGRPCServer(0)
	assert.NoError(t, err)

	conn, err := grpc.DialContext(context.Background(), addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	assert.NoError(t, err)
	defer conn.Close()

	p := &Probe{}
	ctx := context.Background()

	_, err = p.genericRequest(ctx, conn, &configpb.GenericRequest{
		RequestType: &configpb.GenericRequest_ListServiceMethods{ListServiceMethods: "does.not.Exist"},
	})
	assert.Error(t, err)

	_, err = p.genericRequest(ctx, conn, &configpb.GenericRequest{
		RequestType: &configpb.GenericRequest_ListServiceMethods{ListServiceMethods: "cloudprober.servers.grpc.Prober.Echo"},
	})
	assert.Error(t, err)

	_, err = p.genericRequest(ctx, conn, &configpb.GenericRequest{
		RequestType: &configpb.GenericRequest_CallServiceMethod{CallServiceMethod: "cloudprober.servers.grpc.Prober"},
	})
	assert.Error(t, err)
}

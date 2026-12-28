// Copyright 2020-2026 The Cloudprober Authors.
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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	configpb "github.com/cloudprober/cloudprober/probes/grpc/proto"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
)

func (p *Probe) initDescriptorSource() error {
	req := p.c.GetRequest()

	if req == nil {
		return errors.New("request is required for GENERIC gRPC probe")
	}

	if req.GetProtosetFile() != "" {
		if req.GetCallServiceMethod() == "" {
			return fmt.Errorf("only call_service_method request type is supported for protoset descriptor source")
		}

		descSrc, err := newFileDescriptorSource(req.GetProtosetFile())
		if err != nil {
			return fmt.Errorf("error parsing protoset file: %v", err)
		}

		if _, err = descSrc.FindSymbol(context.Background(), req.GetCallServiceMethod()); err != nil {
			return fmt.Errorf("error finding symbol (%s) in protoset file: %v", req.GetCallServiceMethod(), err)
		}
		p.descSrc = descSrc
	}

	return nil
}

type response string

func (r response) String() string {
	return string(r)
}

func (p *Probe) callServiceMethod(ctx context.Context, req *configpb.GenericRequest, descSrc descriptorSource, conn *grpc.ClientConn) (response, error) {
	d, err := descSrc.FindSymbol(ctx, req.GetCallServiceMethod())
	if err != nil {
		return "", fmt.Errorf("error finding method (%s): %w", req.GetCallServiceMethod(), err)
	}
	md, ok := d.(protoreflect.MethodDescriptor)
	if !ok {
		return "", fmt.Errorf("symbol %q is not a method", req.GetCallServiceMethod())
	}

	resolver := descSrc.Resolver()
	reqMsg := dynamicpb.NewMessage(md.Input())
	if body := strings.TrimSpace(req.GetBody()); body != "" {
		unmarshalOpts := protojson.UnmarshalOptions{Resolver: resolver}
		if err := unmarshalOpts.Unmarshal([]byte(body), reqMsg); err != nil {
			return "", fmt.Errorf("error invoking gRPC: %w", err)
		}
	}

	fullMethod := fmt.Sprintf("/%s/%s", md.Parent().FullName(), md.Name())
	marshalOpts := protojson.MarshalOptions{Resolver: resolver}

	if !md.IsStreamingClient() && !md.IsStreamingServer() {
		respMsg := dynamicpb.NewMessage(md.Output())
		if err := conn.Invoke(ctx, fullMethod, reqMsg, respMsg); err != nil {
			return "", fmt.Errorf("gRPC call failed: %w", err)
		}
		return formatDynamicResponse(marshalOpts, respMsg)
	}

	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{
		StreamName:    string(md.Name()),
		ServerStreams: md.IsStreamingServer(),
		ClientStreams: md.IsStreamingClient(),
	}, fullMethod)
	if err != nil {
		return "", fmt.Errorf("gRPC call failed: %w", err)
	}
	// If SendMsg returns io.EOF, fall through to RecvMsg to retrieve the real
	// gRPC status error from the server.
	if err := stream.SendMsg(reqMsg); err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("gRPC call failed: %w", err)
	}
	if err := stream.CloseSend(); err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("gRPC call failed: %w", err)
	}

	var out bytes.Buffer
	for {
		respMsg := dynamicpb.NewMessage(md.Output())
		err := stream.RecvMsg(respMsg)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("gRPC call failed: %w", err)
		}
		resp, err := formatDynamicResponse(marshalOpts, respMsg)
		if err != nil {
			return "", err
		}
		out.WriteString(string(resp))
	}
	return response(out.String()), nil
}

func formatDynamicResponse(opts protojson.MarshalOptions, msg *dynamicpb.Message) (response, error) {
	respBytes, err := opts.Marshal(msg)
	if err != nil {
		return "", fmt.Errorf("error marshaling response JSON: %w", err)
	}
	if len(respBytes) == 0 {
		return "", nil
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, respBytes); err != nil {
		return "", fmt.Errorf("error compacting response JSON (%s): %v", string(respBytes), err)
	}
	return response(buf.String()), nil
}

func (p *Probe) genericRequest(ctx context.Context, conn *grpc.ClientConn, req *configpb.GenericRequest) (response, error) {
	// If we didn't load protoset from a file, we'll get it every time
	// from the server.
	descSrc := p.descSrc
	if descSrc == nil {
		descSrc = &reflectionDescriptorSource{conn: conn}
	}

	switch req.RequestType.(type) {
	case *configpb.GenericRequest_ListServices:
		services, err := descSrc.ListServices(ctx)
		if err != nil {
			return "", fmt.Errorf("error listing services: %w", err)
		}
		return response(strings.Join(services, ",")), nil
	case *configpb.GenericRequest_ListServiceMethods:
		d, err := descSrc.FindSymbol(ctx, req.GetListServiceMethods())
		if err != nil {
			return "", fmt.Errorf("error listing service (%s) methods: %w", req.GetListServiceMethods(), err)
		}
		sd, ok := d.(protoreflect.ServiceDescriptor)
		if !ok {
			return "", fmt.Errorf("symbol %q is not a service", req.GetListServiceMethods())
		}
		methods := make([]string, 0, sd.Methods().Len())
		for i := 0; i < sd.Methods().Len(); i++ {
			methods = append(methods, string(sd.Methods().Get(i).FullName()))
		}
		sort.Strings(methods)
		return response(strings.Join(methods, ",")), nil
	case *configpb.GenericRequest_DescribeServiceMethod:
		d, err := descSrc.FindSymbol(ctx, req.GetDescribeServiceMethod())
		if err != nil {
			return "", fmt.Errorf("error describing method(%s): %w", req.GetDescribeServiceMethod(), err)
		}
		out, err := describeDescriptor(d)
		if err != nil {
			return "", fmt.Errorf("error describing method(%s): %w", req.GetDescribeServiceMethod(), err)
		}
		return response(out), nil
	case *configpb.GenericRequest_CallServiceMethod:
		return p.callServiceMethod(ctx, req, descSrc, conn)
	}

	return "", fmt.Errorf("invalid request type: %v", req)
}

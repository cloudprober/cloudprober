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
	"github.com/jhump/protoreflect/v2/grpcreflect"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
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

func parseRequestMessages(body string, md protoreflect.MethodDescriptor, resolver protoTypeResolver) ([]*dynamicpb.Message, error) {
	unmarshalOpts := protojson.UnmarshalOptions{Resolver: resolver}
	dec := json.NewDecoder(strings.NewReader(body))

	var msgs []*dynamicpb.Message
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("error parsing request body: %w", err)
		}
		msg := dynamicpb.NewMessage(md.Input())
		if err := unmarshalOpts.Unmarshal(raw, msg); err != nil {
			return nil, fmt.Errorf("error parsing request body: %w", err)
		}
		msgs = append(msgs, msg)
	}

	if !md.IsStreamingClient() {
		if len(msgs) == 0 {
			return []*dynamicpb.Message{dynamicpb.NewMessage(md.Input())}, nil
		}
		if len(msgs) > 1 {
			return nil, fmt.Errorf("error parsing request body: method %q is not client-streaming, but request body contained %d messages", md.FullName(), len(msgs))
		}
	}
	return msgs, nil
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
	reqMsgs, err := parseRequestMessages(req.GetBody(), md, resolver)
	if err != nil {
		return "", err
	}

	fullMethod := fmt.Sprintf("/%s/%s", md.Parent().FullName(), md.Name())
	marshalOpts := protojson.MarshalOptions{Resolver: resolver}

	if !md.IsStreamingClient() && !md.IsStreamingServer() {
		respMsg := dynamicpb.NewMessage(md.Output())
		if err := conn.Invoke(ctx, fullMethod, reqMsgs[0], respMsg); err != nil {
			return "", fmt.Errorf("gRPC call failed: %w", err)
		}
		return formatDynamicResponse(marshalOpts, respMsg)
	}

	return invokeStreamingMethod(ctx, conn, md, fullMethod, reqMsgs, marshalOpts)
}

func invokeStreamingMethod(ctx context.Context, conn *grpc.ClientConn, md protoreflect.MethodDescriptor, fullMethod string, reqMsgs []*dynamicpb.Message, marshalOpts protojson.MarshalOptions) (response, error) {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := conn.NewStream(streamCtx, &grpc.StreamDesc{
		StreamName:    string(md.Name()),
		ServerStreams: md.IsStreamingServer(),
		ClientStreams: md.IsStreamingClient(),
	}, fullMethod)
	if err != nil {
		return "", fmt.Errorf("gRPC call failed: %w", err)
	}

	// If SendMsg/CloseSend returns io.EOF, stop sending and let RecvMsg
	// retrieve the real gRPC status error from the server.
	sendAll := func() error {
		for _, msg := range reqMsgs {
			if err := stream.SendMsg(msg); err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
		}
		if err := stream.CloseSend(); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		return nil
	}

	var sendErrCh chan error
	if md.IsStreamingClient() && md.IsStreamingServer() {
		// Bidi RPCs send and receive concurrently to avoid flow-control deadlocks.
		sendErrCh = make(chan error, 1)
		go func() {
			sendErrCh <- sendAll()
		}()
	} else if err := sendAll(); err != nil {
		return "", fmt.Errorf("gRPC call failed: %w", err)
	}

	var out bytes.Buffer
	var recvErr error
	for {
		respMsg := dynamicpb.NewMessage(md.Output())
		err := stream.RecvMsg(respMsg)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			recvErr = err
			break
		}
		resp, err := formatDynamicResponse(marshalOpts, respMsg)
		if err != nil {
			recvErr = err
			break
		}
		if out.Len() > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(string(resp))
	}

	var sendErr error
	if sendErrCh != nil {
		if recvErr != nil {
			cancel()
		}
		sendErr = <-sendErrCh
	}

	if recvErr != nil {
		return "", fmt.Errorf("gRPC call failed: %w", recvErr)
	}
	if sendErr != nil {
		return "", fmt.Errorf("gRPC call failed: %w", sendErr)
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
		client := grpcreflect.NewClientAuto(ctx, conn, grpcreflect.WithFallbackResolvers(protoregistry.GlobalFiles, protoregistry.GlobalTypes))
		defer client.Reset()
		descSrc = &reflectionDescriptorSource{client: client}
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

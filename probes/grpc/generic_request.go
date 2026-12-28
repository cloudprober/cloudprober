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
	"os"
	"sort"
	"strings"

	configpb "github.com/cloudprober/cloudprober/probes/grpc/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	rpb "google.golang.org/grpc/reflection/grpc_reflection_v1"
	rpbalpha "google.golang.org/grpc/reflection/grpc_reflection_v1alpha"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

type descriptorSource interface {
	ListServices(ctx context.Context) ([]string, error)
	FindSymbol(ctx context.Context, symbol string) (protoreflect.Descriptor, error)
	Resolver() *dynamicpb.Types
}

type fileDescriptorSource struct {
	files *protoregistry.Files
}

func newFileDescriptorSource(path string) (*fileDescriptorSource, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var fds descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(b, &fds); err != nil {
		return nil, err
	}
	files, err := protodesc.NewFiles(&fds)
	if err != nil {
		return nil, err
	}
	return &fileDescriptorSource{files: files}, nil
}

func (s *fileDescriptorSource) ListServices(_ context.Context) ([]string, error) {
	var svcs []string
	s.files.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		services := fd.Services()
		for i := 0; i < services.Len(); i++ {
			svcs = append(svcs, string(services.Get(i).FullName()))
		}
		return true
	})
	sort.Strings(svcs)
	return svcs, nil
}

func (s *fileDescriptorSource) FindSymbol(_ context.Context, symbol string) (protoreflect.Descriptor, error) {
	return s.files.FindDescriptorByName(normalizeSymbol(symbol))
}

func (s *fileDescriptorSource) Resolver() *dynamicpb.Types {
	return dynamicpb.NewTypes(s.files)
}

// reflectionDescriptorSource resolves service/method descriptors via gRPC
// server reflection (trying v1 first and falling back to v1alpha).
type reflectionDescriptorSource struct {
	conn  *grpc.ClientConn
	files *protoregistry.Files
}

type reflectionStream interface {
	listServices() ([]string, error)
	fileContainingSymbol(symbol string) ([][]byte, error)
	fileByFilename(filename string) ([][]byte, error)
	closeSend() error
}

type v1ReflectionStream struct {
	stream rpb.ServerReflection_ServerReflectionInfoClient
}

func (s *v1ReflectionStream) listServices() ([]string, error) {
	if err := s.stream.Send(&rpb.ServerReflectionRequest{
		MessageRequest: &rpb.ServerReflectionRequest_ListServices{ListServices: ""},
	}); err != nil {
		return nil, err
	}
	resp, err := s.stream.Recv()
	if err != nil {
		return nil, err
	}
	if errResp := resp.GetErrorResponse(); errResp != nil {
		return nil, status.Error(codes.Code(errResp.GetErrorCode()), errResp.GetErrorMessage())
	}
	listResp := resp.GetListServicesResponse()
	if listResp == nil {
		return nil, errors.New("unexpected empty list_services response from reflection server")
	}
	svcs := make([]string, 0, len(listResp.GetService()))
	for _, svc := range listResp.GetService() {
		svcs = append(svcs, svc.GetName())
	}
	return svcs, nil
}

func (s *v1ReflectionStream) fileContainingSymbol(symbol string) ([][]byte, error) {
	if err := s.stream.Send(&rpb.ServerReflectionRequest{
		MessageRequest: &rpb.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: symbol},
	}); err != nil {
		return nil, err
	}
	return s.recvFileDescriptors()
}

func (s *v1ReflectionStream) fileByFilename(filename string) ([][]byte, error) {
	if err := s.stream.Send(&rpb.ServerReflectionRequest{
		MessageRequest: &rpb.ServerReflectionRequest_FileByFilename{FileByFilename: filename},
	}); err != nil {
		return nil, err
	}
	return s.recvFileDescriptors()
}

func (s *v1ReflectionStream) recvFileDescriptors() ([][]byte, error) {
	resp, err := s.stream.Recv()
	if err != nil {
		return nil, err
	}
	if errResp := resp.GetErrorResponse(); errResp != nil {
		return nil, status.Error(codes.Code(errResp.GetErrorCode()), errResp.GetErrorMessage())
	}
	fdResp := resp.GetFileDescriptorResponse()
	if fdResp == nil {
		return nil, errors.New("unexpected empty file_descriptor_response from reflection server")
	}
	return fdResp.GetFileDescriptorProto(), nil
}

func (s *v1ReflectionStream) closeSend() error { return s.stream.CloseSend() }

type v1alphaReflectionStream struct {
	stream rpbalpha.ServerReflection_ServerReflectionInfoClient
}

func (s *v1alphaReflectionStream) listServices() ([]string, error) {
	if err := s.stream.Send(&rpbalpha.ServerReflectionRequest{
		MessageRequest: &rpbalpha.ServerReflectionRequest_ListServices{ListServices: ""},
	}); err != nil {
		return nil, err
	}
	resp, err := s.stream.Recv()
	if err != nil {
		return nil, err
	}
	if errResp := resp.GetErrorResponse(); errResp != nil {
		return nil, status.Error(codes.Code(errResp.GetErrorCode()), errResp.GetErrorMessage())
	}
	listResp := resp.GetListServicesResponse()
	if listResp == nil {
		return nil, errors.New("unexpected empty list_services response from reflection server")
	}
	svcs := make([]string, 0, len(listResp.GetService()))
	for _, svc := range listResp.GetService() {
		svcs = append(svcs, svc.GetName())
	}
	return svcs, nil
}

func (s *v1alphaReflectionStream) fileContainingSymbol(symbol string) ([][]byte, error) {
	if err := s.stream.Send(&rpbalpha.ServerReflectionRequest{
		MessageRequest: &rpbalpha.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: symbol},
	}); err != nil {
		return nil, err
	}
	return s.recvFileDescriptors()
}

func (s *v1alphaReflectionStream) fileByFilename(filename string) ([][]byte, error) {
	if err := s.stream.Send(&rpbalpha.ServerReflectionRequest{
		MessageRequest: &rpbalpha.ServerReflectionRequest_FileByFilename{FileByFilename: filename},
	}); err != nil {
		return nil, err
	}
	return s.recvFileDescriptors()
}

func (s *v1alphaReflectionStream) recvFileDescriptors() ([][]byte, error) {
	resp, err := s.stream.Recv()
	if err != nil {
		return nil, err
	}
	if errResp := resp.GetErrorResponse(); errResp != nil {
		return nil, status.Error(codes.Code(errResp.GetErrorCode()), errResp.GetErrorMessage())
	}
	fdResp := resp.GetFileDescriptorResponse()
	if fdResp == nil {
		return nil, errors.New("unexpected empty file_descriptor_response from reflection server")
	}
	return fdResp.GetFileDescriptorProto(), nil
}

func (s *v1alphaReflectionStream) closeSend() error { return s.stream.CloseSend() }

func (s *reflectionDescriptorSource) withStream(ctx context.Context, fn func(reflectionStream) error) error {
	v1Stream, err := rpb.NewServerReflectionClient(s.conn).ServerReflectionInfo(ctx)
	if err == nil {
		rs := &v1ReflectionStream{stream: v1Stream}
		err = fn(rs)
		_ = rs.closeSend()
		if err == nil || status.Code(err) != codes.Unimplemented {
			return err
		}
	} else if status.Code(err) != codes.Unimplemented {
		return err
	}

	v1alphaStream, err := rpbalpha.NewServerReflectionClient(s.conn).ServerReflectionInfo(ctx)
	if err != nil {
		return err
	}
	rs := &v1alphaReflectionStream{stream: v1alphaStream}
	err = fn(rs)
	_ = rs.closeSend()
	return err
}

func (s *reflectionDescriptorSource) ListServices(ctx context.Context) ([]string, error) {
	var svcs []string
	err := s.withStream(ctx, func(rs reflectionStream) error {
		var err error
		svcs, err = rs.listServices()
		return err
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(svcs)
	return svcs, nil
}

func (s *reflectionDescriptorSource) FindSymbol(ctx context.Context, symbol string) (protoreflect.Descriptor, error) {
	fullName := normalizeSymbol(symbol)
	seen := make(map[string]*descriptorpb.FileDescriptorProto)

	addRawFiles := func(rawFiles [][]byte, queue *[]string) error {
		for _, raw := range rawFiles {
			var fdp descriptorpb.FileDescriptorProto
			if err := proto.Unmarshal(raw, &fdp); err != nil {
				return fmt.Errorf("failed to unmarshal file descriptor: %w", err)
			}
			if _, exists := seen[fdp.GetName()]; exists {
				continue
			}
			seen[fdp.GetName()] = &fdp
			for _, dep := range fdp.GetDependency() {
				if _, ok := seen[dep]; !ok {
					*queue = append(*queue, dep)
				}
			}
		}
		return nil
	}

	err := s.withStream(ctx, func(rs reflectionStream) error {
		rawFiles, err := rs.fileContainingSymbol(string(fullName))
		if err != nil {
			return err
		}
		var queue []string
		if err := addRawFiles(rawFiles, &queue); err != nil {
			return err
		}
		for len(queue) > 0 {
			dep := queue[0]
			queue = queue[1:]
			if _, ok := seen[dep]; ok {
				continue
			}
			depFiles, err := rs.fileByFilename(dep)
			if err != nil {
				// Fall back to well-known / compiled-in descriptors if the
				// reflection server doesn't serve them directly.
				if fd, gerr := protoregistry.GlobalFiles.FindFileByPath(dep); gerr == nil {
					fdp := protodesc.ToFileDescriptorProto(fd)
					seen[fdp.GetName()] = fdp
					for _, subDep := range fdp.GetDependency() {
						if _, ok := seen[subDep]; !ok {
							queue = append(queue, subDep)
						}
					}
					continue
				}
				return fmt.Errorf("failed to fetch dependency %q: %w", dep, err)
			}
			if err := addRawFiles(depFiles, &queue); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	fdps := make([]*descriptorpb.FileDescriptorProto, 0, len(seen))
	for _, fdp := range seen {
		fdps = append(fdps, fdp)
	}
	files, err := protodesc.NewFiles(&descriptorpb.FileDescriptorSet{File: fdps})
	if err != nil {
		return nil, fmt.Errorf("failed to build descriptor registry: %w", err)
	}
	s.files = files
	return files.FindDescriptorByName(fullName)
}

func (s *reflectionDescriptorSource) Resolver() *dynamicpb.Types {
	if s.files == nil {
		return nil
	}
	return dynamicpb.NewTypes(s.files)
}

func normalizeSymbol(symbol string) protoreflect.FullName {
	s := strings.TrimPrefix(strings.TrimSpace(symbol), ".")
	s = strings.TrimPrefix(s, "/")
	s = strings.ReplaceAll(s, "/", ".")
	return protoreflect.FullName(s)
}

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

func describeDescriptor(d protoreflect.Descriptor) (string, error) {
	var msg proto.Message
	switch desc := d.(type) {
	case protoreflect.MethodDescriptor:
		mdProto := protodesc.ToMethodDescriptorProto(desc)
		if mdProto.Options == nil {
			mdProto.Options = &descriptorpb.MethodOptions{}
		}
		msg = mdProto
	case protoreflect.ServiceDescriptor:
		msg = protodesc.ToServiceDescriptorProto(desc)
	case protoreflect.MessageDescriptor:
		msg = protodesc.ToDescriptorProto(desc)
	case protoreflect.EnumDescriptor:
		msg = protodesc.ToEnumDescriptorProto(desc)
	default:
		return "", fmt.Errorf("unsupported descriptor type %T for %s", d, d.FullName())
	}
	formatted := prototext.MarshalOptions{}.Format(msg)
	return strings.ReplaceAll(strings.TrimSpace(formatted), "  ", " "), nil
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
	if err := stream.SendMsg(reqMsg); err != nil {
		return "", fmt.Errorf("gRPC call failed: %w", err)
	}
	if err := stream.CloseSend(); err != nil {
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

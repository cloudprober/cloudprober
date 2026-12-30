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
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	rpb "google.golang.org/grpc/reflection/grpc_reflection_v1"
	rpbalpha "google.golang.org/grpc/reflection/grpc_reflection_v1alpha"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

type protoTypeResolver interface {
	protoregistry.MessageTypeResolver
	protoregistry.ExtensionTypeResolver
}

// compositeResolver resolves dynamic message/extension types first, falling
// back to protoregistry.GlobalTypes (e.g. well-known types) and, if configured,
// an on-demand symbol lookup (e.g. server reflection for google.protobuf.Any
// payloads whose concrete type is not statically imported by the service).
type compositeResolver struct {
	primary    *dynamicpb.Types
	findSymbol func(string) (protoreflect.Descriptor, error)
}

func (r compositeResolver) findDynamicMessage(name string) (protoreflect.MessageType, error) {
	if r.findSymbol == nil {
		return nil, protoregistry.NotFound
	}
	d, err := r.findSymbol(name)
	if err != nil {
		return nil, err
	}
	md, ok := d.(protoreflect.MessageDescriptor)
	if !ok {
		return nil, protoregistry.NotFound
	}
	return dynamicpb.NewMessageType(md), nil
}

func (r compositeResolver) FindMessageByName(message protoreflect.FullName) (protoreflect.MessageType, error) {
	if r.primary != nil {
		if mt, err := r.primary.FindMessageByName(message); err == nil {
			return mt, nil
		}
	}
	if mt, err := protoregistry.GlobalTypes.FindMessageByName(message); err == nil {
		return mt, nil
	}
	return r.findDynamicMessage(string(message))
}

func (r compositeResolver) FindMessageByURL(url string) (protoreflect.MessageType, error) {
	if r.primary != nil {
		if mt, err := r.primary.FindMessageByURL(url); err == nil {
			return mt, nil
		}
	}
	if mt, err := protoregistry.GlobalTypes.FindMessageByURL(url); err == nil {
		return mt, nil
	}
	name := url
	if slash := strings.LastIndex(name, "/"); slash >= 0 {
		name = name[slash+1:]
	}
	return r.findDynamicMessage(name)
}

// FindExtensionByName and FindExtensionByNumber only resolve extensions
// defined within the loaded file set (the method's import tree) or compiled
// into GlobalTypes; proto2 extensions declared in unrelated files on the
// server are not queried via AllExtensionNumbersOfType reflection.
func (r compositeResolver) FindExtensionByName(field protoreflect.FullName) (protoreflect.ExtensionType, error) {
	if r.primary != nil {
		if xt, err := r.primary.FindExtensionByName(field); err == nil {
			return xt, nil
		}
	}
	return protoregistry.GlobalTypes.FindExtensionByName(field)
}

func (r compositeResolver) FindExtensionByNumber(message protoreflect.FullName, field protoreflect.FieldNumber) (protoreflect.ExtensionType, error) {
	if r.primary != nil {
		if xt, err := r.primary.FindExtensionByNumber(message, field); err == nil {
			return xt, nil
		}
	}
	return protoregistry.GlobalTypes.FindExtensionByNumber(message, field)
}

type descriptorSource interface {
	ListServices(ctx context.Context) ([]string, error)
	FindSymbol(ctx context.Context, symbol string) (protoreflect.Descriptor, error)
	Resolver(ctx context.Context) protoTypeResolver
}

type fileDescriptorSource struct {
	files    *protoregistry.Files
	resolver protoTypeResolver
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

	// Deduplicate files by name and fill any missing well-known dependencies
	// from protoregistry.GlobalFiles.
	seen := make(map[string]*descriptorpb.FileDescriptorProto, len(fds.GetFile()))
	var queue []string
	for _, fdp := range fds.GetFile() {
		if _, ok := seen[fdp.GetName()]; ok {
			continue
		}
		seen[fdp.GetName()] = fdp
		queue = append(queue, fdp.GetDependency()...)
	}
	for len(queue) > 0 {
		dep := queue[0]
		queue = queue[1:]
		if _, ok := seen[dep]; ok {
			continue
		}
		if fd, gerr := protoregistry.GlobalFiles.FindFileByPath(dep); gerr == nil {
			fdp := protodesc.ToFileDescriptorProto(fd)
			seen[fdp.GetName()] = fdp
			queue = append(queue, fdp.GetDependency()...)
		}
	}

	deduped := make([]*descriptorpb.FileDescriptorProto, 0, len(seen))
	for _, fdp := range seen {
		deduped = append(deduped, fdp)
	}
	files, err := protodesc.NewFiles(&descriptorpb.FileDescriptorSet{File: deduped})
	if err != nil {
		return nil, err
	}
	return &fileDescriptorSource{
		files:    files,
		resolver: compositeResolver{primary: dynamicpb.NewTypes(files)},
	}, nil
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

func (s *fileDescriptorSource) Resolver(_ context.Context) protoTypeResolver {
	return s.resolver
}

// reflectionDescriptorSource resolves service/method descriptors via gRPC
// server reflection (trying v1 first and falling back to v1alpha).
type reflectionDescriptorSource struct {
	conn       *grpc.ClientConn
	files      *protoregistry.Files
	useV1Alpha bool
}

type reflectionStream interface {
	listServices() ([]string, error)
	fileContainingSymbol(symbol string) ([][]byte, error)
	fileByFilename(filename string) ([][]byte, error)
	closeSend() error
}

func reflectionError(code int32, msg string) error {
	c := codes.Code(code)
	if c == codes.OK {
		c = codes.Unknown
	}
	return status.Error(c, msg)
}

// genericReflectionStream adapts either grpc_reflection_v1 or
// grpc_reflection_v1alpha streams without duplicating send/recv/error logic.
type genericReflectionStream[Req, Resp any] struct {
	send      func(*Req) error
	recv      func() (*Resp, error)
	closeFn   func() error
	listReq   func() *Req
	symbolReq func(string) *Req
	fileReq   func(string) *Req
	parseErr  func(*Resp) error
	parseList func(*Resp) ([]string, error)
	parseFD   func(*Resp) ([][]byte, error)
}

func (s *genericReflectionStream[Req, Resp]) roundTrip(req *Req) (*Resp, error) {
	// If Send returns io.EOF, fall through to Recv to retrieve the server's
	// gRPC status error (e.g. codes.Unimplemented for v1 -> v1alpha fallback).
	if err := s.send(req); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	resp, err := s.recv()
	if err != nil {
		return nil, err
	}
	if err := s.parseErr(resp); err != nil {
		return nil, err
	}
	return resp, nil
}

func (s *genericReflectionStream[Req, Resp]) listServices() ([]string, error) {
	resp, err := s.roundTrip(s.listReq())
	if err != nil {
		return nil, err
	}
	return s.parseList(resp)
}

func (s *genericReflectionStream[Req, Resp]) fileContainingSymbol(symbol string) ([][]byte, error) {
	resp, err := s.roundTrip(s.symbolReq(symbol))
	if err != nil {
		return nil, err
	}
	return s.parseFD(resp)
}

func (s *genericReflectionStream[Req, Resp]) fileByFilename(filename string) ([][]byte, error) {
	resp, err := s.roundTrip(s.fileReq(filename))
	if err != nil {
		return nil, err
	}
	return s.parseFD(resp)
}

func (s *genericReflectionStream[Req, Resp]) closeSend() error { return s.closeFn() }

func openV1ReflectionStream(ctx context.Context, conn *grpc.ClientConn) (reflectionStream, error) {
	st, err := rpb.NewServerReflectionClient(conn).ServerReflectionInfo(ctx)
	if err != nil {
		return nil, err
	}
	return &genericReflectionStream[rpb.ServerReflectionRequest, rpb.ServerReflectionResponse]{
		send:    st.Send,
		recv:    st.Recv,
		closeFn: st.CloseSend,
		listReq: func() *rpb.ServerReflectionRequest {
			return &rpb.ServerReflectionRequest{MessageRequest: &rpb.ServerReflectionRequest_ListServices{ListServices: "*"}}
		},
		symbolReq: func(sym string) *rpb.ServerReflectionRequest {
			return &rpb.ServerReflectionRequest{MessageRequest: &rpb.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: sym}}
		},
		fileReq: func(f string) *rpb.ServerReflectionRequest {
			return &rpb.ServerReflectionRequest{MessageRequest: &rpb.ServerReflectionRequest_FileByFilename{FileByFilename: f}}
		},
		parseErr: func(resp *rpb.ServerReflectionResponse) error {
			if e := resp.GetErrorResponse(); e != nil {
				return reflectionError(e.GetErrorCode(), e.GetErrorMessage())
			}
			return nil
		},
		parseList: func(resp *rpb.ServerReflectionResponse) ([]string, error) {
			lr := resp.GetListServicesResponse()
			if lr == nil {
				return nil, errors.New("unexpected empty list_services response from reflection server")
			}
			svcs := make([]string, 0, len(lr.GetService()))
			for _, svc := range lr.GetService() {
				svcs = append(svcs, svc.GetName())
			}
			return svcs, nil
		},
		parseFD: func(resp *rpb.ServerReflectionResponse) ([][]byte, error) {
			fd := resp.GetFileDescriptorResponse()
			if fd == nil {
				return nil, errors.New("unexpected empty file_descriptor_response from reflection server")
			}
			return fd.GetFileDescriptorProto(), nil
		},
	}, nil
}

func openV1AlphaReflectionStream(ctx context.Context, conn *grpc.ClientConn) (reflectionStream, error) {
	st, err := rpbalpha.NewServerReflectionClient(conn).ServerReflectionInfo(ctx)
	if err != nil {
		return nil, err
	}
	return &genericReflectionStream[rpbalpha.ServerReflectionRequest, rpbalpha.ServerReflectionResponse]{
		send:    st.Send,
		recv:    st.Recv,
		closeFn: st.CloseSend,
		listReq: func() *rpbalpha.ServerReflectionRequest {
			return &rpbalpha.ServerReflectionRequest{MessageRequest: &rpbalpha.ServerReflectionRequest_ListServices{ListServices: "*"}}
		},
		symbolReq: func(sym string) *rpbalpha.ServerReflectionRequest {
			return &rpbalpha.ServerReflectionRequest{MessageRequest: &rpbalpha.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: sym}}
		},
		fileReq: func(f string) *rpbalpha.ServerReflectionRequest {
			return &rpbalpha.ServerReflectionRequest{MessageRequest: &rpbalpha.ServerReflectionRequest_FileByFilename{FileByFilename: f}}
		},
		parseErr: func(resp *rpbalpha.ServerReflectionResponse) error {
			if e := resp.GetErrorResponse(); e != nil {
				return reflectionError(e.GetErrorCode(), e.GetErrorMessage())
			}
			return nil
		},
		parseList: func(resp *rpbalpha.ServerReflectionResponse) ([]string, error) {
			lr := resp.GetListServicesResponse()
			if lr == nil {
				return nil, errors.New("unexpected empty list_services response from reflection server")
			}
			svcs := make([]string, 0, len(lr.GetService()))
			for _, svc := range lr.GetService() {
				svcs = append(svcs, svc.GetName())
			}
			return svcs, nil
		},
		parseFD: func(resp *rpbalpha.ServerReflectionResponse) ([][]byte, error) {
			fd := resp.GetFileDescriptorResponse()
			if fd == nil {
				return nil, errors.New("unexpected empty file_descriptor_response from reflection server")
			}
			return fd.GetFileDescriptorProto(), nil
		},
	}, nil
}

func (s *reflectionDescriptorSource) withStream(ctx context.Context, fn func(reflectionStream) error) error {
	runAttempt := func(open func(context.Context, *grpc.ClientConn) (reflectionStream, error)) error {
		streamCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		rs, err := open(streamCtx, s.conn)
		if err != nil {
			return err
		}
		err = fn(rs)
		_ = rs.closeSend()
		return err
	}

	if !s.useV1Alpha {
		err := runAttempt(openV1ReflectionStream)
		if err == nil {
			return nil
		}
		// Fall back to v1alpha on Unimplemented, and also on Unavailable since
		// some servers/proxies close the stream without status headers when v1
		// reflection is unknown (see grpcurl#434).
		code := status.Code(err)
		if code != codes.Unimplemented && code != codes.Unavailable {
			return err
		}
		s.useV1Alpha = true
	}
	return runAttempt(openV1AlphaReflectionStream)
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

func (s *reflectionDescriptorSource) findDescriptor(ctx context.Context, symbol string) (protoreflect.Descriptor, *protoregistry.Files, error) {
	fullName := normalizeSymbol(symbol)
	var seen map[string]*descriptorpb.FileDescriptorProto

	err := s.withStream(ctx, func(rs reflectionStream) error {
		seen = make(map[string]*descriptorpb.FileDescriptorProto)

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
		return nil, nil, err
	}

	fdps := make([]*descriptorpb.FileDescriptorProto, 0, len(seen))
	for _, fdp := range seen {
		fdps = append(fdps, fdp)
	}
	files, err := protodesc.NewFiles(&descriptorpb.FileDescriptorSet{File: fdps})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to build descriptor registry: %w", err)
	}
	d, err := files.FindDescriptorByName(fullName)
	if err != nil {
		return nil, nil, err
	}
	return d, files, nil
}

func (s *reflectionDescriptorSource) FindSymbol(ctx context.Context, symbol string) (protoreflect.Descriptor, error) {
	d, files, err := s.findDescriptor(ctx, symbol)
	if err != nil {
		return nil, err
	}
	s.files = files
	return d, nil
}

// Resolver returns a type resolver backed by the descriptors populated by the
// preceding FindSymbol call, falling back to protoregistry.GlobalTypes and
// on-demand server reflection (for google.protobuf.Any payloads).
func (s *reflectionDescriptorSource) Resolver(ctx context.Context) protoTypeResolver {
	var primary *dynamicpb.Types
	if s.files != nil {
		primary = dynamicpb.NewTypes(s.files)
	}
	cache := make(map[string]protoreflect.Descriptor)
	return compositeResolver{
		primary: primary,
		findSymbol: func(sym string) (protoreflect.Descriptor, error) {
			if d, ok := cache[sym]; ok {
				return d, nil
			}
			d, _, err := s.findDescriptor(ctx, sym)
			if err != nil {
				return nil, err
			}
			cache[sym] = d
			return d, nil
		},
	}
}

func normalizeSymbol(symbol string) protoreflect.FullName {
	s := strings.TrimPrefix(strings.TrimSpace(symbol), ".")
	s = strings.TrimPrefix(s, "/")
	s = strings.ReplaceAll(s, "/", ".")
	return protoreflect.FullName(s)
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
	case protoreflect.FieldDescriptor:
		msg = protodesc.ToFieldDescriptorProto(desc)
	case protoreflect.EnumValueDescriptor:
		msg = protodesc.ToEnumValueDescriptorProto(desc)
	case protoreflect.OneofDescriptor:
		msg = protodesc.ToOneofDescriptorProto(desc)
	case protoreflect.FileDescriptor:
		msg = protodesc.ToFileDescriptorProto(desc)
	default:
		return "", fmt.Errorf("unsupported descriptor type %T for %s", d, d.FullName())
	}
	formatted := prototext.MarshalOptions{}.Format(msg)
	return strings.ReplaceAll(strings.TrimSpace(formatted), "  ", " "), nil
}

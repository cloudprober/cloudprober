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
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/jhump/protoreflect/v2/grpcreflect"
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

type descriptorSource interface {
	ListServices(ctx context.Context) ([]string, error)
	FindSymbol(ctx context.Context, symbol string) (protoreflect.Descriptor, error)
	Resolver() protoTypeResolver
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
		resolver: dynamicpb.NewTypes(files),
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

func (s *fileDescriptorSource) Resolver() protoTypeResolver {
	return s.resolver
}

type reflectionDescriptorSource struct {
	client *grpcreflect.Client
}

func (s *reflectionDescriptorSource) ListServices(_ context.Context) ([]string, error) {
	names, err := s.client.ListServices()
	if err != nil {
		return nil, err
	}
	svcs := make([]string, len(names))
	for i, n := range names {
		svcs[i] = string(n)
	}
	sort.Strings(svcs)
	return svcs, nil
}

func (s *reflectionDescriptorSource) FindSymbol(_ context.Context, symbol string) (protoreflect.Descriptor, error) {
	return s.client.AsResolver().FindDescriptorByName(normalizeSymbol(symbol))
}

func (s *reflectionDescriptorSource) Resolver() protoTypeResolver {
	return s.client.AsResolver().AsTypeResolver()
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

package rms

import (
	_ "embed"
	"fmt"
	"sync"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
)

// descriptorSet is the FileDescriptorSet of the two proto files (doc.go
// names the command that wrote it).
//
//go:embed proto/rack_manager.desc
var descriptorSet []byte

// The proto text the descriptor set was built from. It is embedded so the
// tests can check the two against each other.
//
//go:embed proto/rack_manager.proto
var rackManagerProto string

//go:embed proto/rack_manager_v2.proto
var rackManagerV2Proto string

// Service names of the two proto files.
const (
	ServiceRackManager   = "rack_manager.RackManager"
	ServiceRackManagerV2 = "rack_manager_v2.RackManagerV2"
)

var (
	filesOnce sync.Once
	files     *protoregistry.Files
	filesErr  error
)

// descriptors returns the registry built from the embedded descriptor set.
func descriptors() (*protoregistry.Files, error) {
	filesOnce.Do(func() {
		var set descriptorpb.FileDescriptorSet
		if err := proto.Unmarshal(descriptorSet, &set); err != nil {
			filesErr = fmt.Errorf("rms: embedded descriptor set: %w", err)
			return
		}
		files, filesErr = protodesc.NewFiles(&set)
		if filesErr != nil {
			filesErr = fmt.Errorf("rms: embedded descriptor set: %w", filesErr)
		}
	})
	return files, filesErr
}

// methodDescriptor finds an RPC of one of the two services.
func methodDescriptor(service, method string) (protoreflect.MethodDescriptor, error) {
	registry, err := descriptors()
	if err != nil {
		return nil, err
	}
	d, err := registry.FindDescriptorByName(protoreflect.FullName(service))
	if err != nil {
		return nil, fmt.Errorf("rms: service %s: %w", service, err)
	}
	sd, ok := d.(protoreflect.ServiceDescriptor)
	if !ok {
		return nil, fmt.Errorf("rms: %s is not a service", service)
	}
	md := sd.Methods().ByName(protoreflect.Name(method))
	if md == nil {
		return nil, fmt.Errorf("rms: service %s has no method %s", service, method)
	}
	return md, nil
}

// messageDescriptor finds a message by its full name.
func messageDescriptor(name string) (protoreflect.MessageDescriptor, error) {
	registry, err := descriptors()
	if err != nil {
		return nil, err
	}
	d, err := registry.FindDescriptorByName(protoreflect.FullName(name))
	if err != nil {
		return nil, fmt.Errorf("rms: message %s: %w", name, err)
	}
	md, ok := d.(protoreflect.MessageDescriptor)
	if !ok {
		return nil, fmt.Errorf("rms: %s is not a message", name)
	}
	return md, nil
}

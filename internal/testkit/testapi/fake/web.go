package fake

import (
	"sync"

	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	netgexpb "github.com/legrch/netgex/proto/netgex/api"
)

// Contradiction registers the contract of the service netgex.testweb.v1.Web and returns
// its method Get, which is internal and has a path on HTTP.
var Contradiction = sync.OnceValue(func() protoreflect.MethodDescriptor {
	options := &descriptorpb.MethodOptions{}
	proto.SetExtension(options, netgexpb.E_Internal, &netgexpb.Internal{})
	proto.SetExtension(options, annotations.E_Http, &annotations.HttpRule{
		Pattern: &annotations.HttpRule_Get{Get: "/v1/web"},
	})
	empty := proto.String(".google.protobuf.Empty")
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name: proto.String("web.proto"), Package: proto.String("netgex.testweb.v1"), Syntax: proto.String("proto3"),
		Dependency: []string{"google/protobuf/empty.proto"},
		Service: []*descriptorpb.ServiceDescriptorProto{{Name: proto.String("Web"), Method: []*descriptorpb.MethodDescriptorProto{
			{Name: proto.String("Get"), InputType: empty, OutputType: empty, Options: options},
		}}},
	}, protoregistry.GlobalFiles)
	if err == nil {
		err = protoregistry.GlobalFiles.RegisterFile(file)
	}
	if err != nil {
		panic(err)
	}
	return file.Services().Get(0).Methods().Get(0)
})

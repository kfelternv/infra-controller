// Package rms is the client side of librms (the nv-rms-client crate Core
// links, `librms = { git = ".../nv-rms-client.git", tag = "v0.11.0" }` in the
// workspace Cargo.toml): the gRPC services rack_manager.RackManager and
// rack_manager_v2.RackManagerV2 as Core's component manager calls them.
//
// # Protocol source
//
// proto/rack_manager.proto and proto/rack_manager_v2.proto are verbatim copies
// of proto/rack_manager.proto and proto/rack_manager_v2.proto of
// https://github.com/dsx-ai-factory/nv-rms-client at tag v0.11.0 (commit
// 85c77bc3159014d061b48cee77fdc0011970ef64, the revision Cargo.lock pins).
//
// There are no generated Go stubs. proto/rack_manager.desc is the
// FileDescriptorSet of the two files (and google/protobuf/timestamp.proto),
// written by
//
//	protoc -I . --include_imports --descriptor_set_out=rack_manager.desc \
//	    rack_manager.proto rack_manager_v2.proto
//
// (libprotoc 32.1) in the proto directory. Messages are built at run time
// from that descriptor set with protodesc and dynamicpb, so field numbers,
// types and presence are the ones of the .proto text; the Go structs in
// messages.go name the fields they carry by their proto field names, and the
// tests check every struct against the descriptors. RPCs go through
// grpc.ClientConn.Invoke with the full method name of the service descriptor.
//
// # What differs from librms
//
// librms builds its connection lazily inside a call, probes it with
// GetVersion and retries the build (60 times, 10 seconds apart, by default)
// before the call is made. This client holds one grpc.ClientConn that
// connects on first use; a call made while RMS is unreachable fails with the
// gRPC status of the connection attempt instead of waiting for RMS. Either
// way the caller sees RackManagerError::ApiInvocationError (Error with a
// Status here).
package rms

package generator

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"testing"

	"github.com/bufbuild/protocompile"
	"google.golang.org/protobuf/compiler/protogen"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/pluginpb"
)

// userProto and invoiceProto are the README fixtures.
const userProto = `syntax = "proto3";
package user;

import "sdmprotos/annotations.proto";

option go_package = "example.com/app/user";

message User {
  int64  id      = 1 [(sdm.primary_key) = true, (sdm.auto_increment) = true];
  string user_id = 2 [(sdm.pii) = true, (sdm.chain_identifier_key) = true, (sdm.unique) = true];
  string email   = 3 [(sdm.pii) = true, (sdm.hashed) = true, (sdm.unique) = true];
  string name    = 5 [(sdm.pii) = true];
  string pan     = 6 [(sdm.unique) = true];
  string country = 7;
}
`

const invoiceProto = `syntax = "proto3";
package invoice;

import "google/protobuf/timestamp.proto";
import "sdmprotos/annotations.proto";

option go_package = "example.com/app/invoice";

message Invoice {
  string invoice_id = 1 [(sdm.primary_key) = true, (sdm.chain_identifier_key) = true];
  string seller_gst = 2 [(sdm.pii) = true, (sdm.hashed) = true];
  string buyer_gst  = 3 [(sdm.pii) = true, (sdm.hashed) = true];
  string seller_id  = 4 [(sdm.references) = "User.user_id"];
  string buyer_id   = 5 [(sdm.references) = "User.user_id"];
  int64  amount     = 6;
  string metadata   = 7 [(sdm.json) = true];
  Money  price      = 8 [(sdm.pii) = true];
  repeated string tags  = 9;
  repeated Money  items = 10;
  google.protobuf.Timestamp issued_at = 11;
}

message Money {
  int64  value = 1;
  string unit  = 2;
}
`

// ledgerProto holds a chain-only message (no primary key, no pii field).
const ledgerProto = `syntax = "proto3";
package ledger;

import "sdmprotos/annotations.proto";

option go_package = "example.com/app/ledger";

message Entry {
  string entry_id = 1 [(sdm.chain_identifier_key) = true];
  string memo     = 2;
  string note     = 3 [(sdm.hashed) = true];
  string owner_id = 4 [(sdm.references) = "User.user_id"];
}
`

// fixtureSources returns the default proto set keyed by import path.
func fixtureSources() map[string]string {
	return map[string]string{
		"user/user.proto":       userProto,
		"invoice/invoice.proto": invoiceProto,
		"ledger/ledger.proto":   ledgerProto,
	}
}

// newTestPlugin compiles sources (path -> proto text) the same way
// cmd/sdm/main.go runGenerate does and returns a protogen.Plugin. order lists
// the files to generate, in order; when nil all sources are used, sorted.
func newTestPlugin(t testing.TB, sources map[string]string, order []string) *protogen.Plugin {
	t.Helper()
	gen, err := buildTestPlugin(sources, order)
	if err != nil {
		t.Fatalf("building plugin: %v", err)
	}
	return gen
}

func buildTestPlugin(sources map[string]string, order []string) (*protogen.Plugin, error) {
	if order == nil {
		for p := range sources {
			order = append(order, p)
		}
		sort.Strings(order)
	}
	compiler := protocompile.Compiler{
		Resolver: protocompile.WithStandardImports(protocompile.CompositeResolver{
			&protocompile.SourceResolver{
				Accessor: func(path string) (io.ReadCloser, error) {
					if s, ok := sources[path]; ok {
						return io.NopCloser(strings.NewReader(s)), nil
					}
					return nil, fmt.Errorf("not in sources: %s", path)
				},
			},
			// Repo root, so `import "sdmprotos/annotations.proto"` resolves.
			&protocompile.SourceResolver{ImportPaths: []string{"../.."}},
		}),
	}
	files, err := compiler.Compile(context.Background(), order...)
	if err != nil {
		return nil, fmt.Errorf("compile: %w", err)
	}

	req := &pluginpb.CodeGeneratorRequest{
		FileToGenerate: order,
		Parameter:      proto.String("paths=source_relative"),
	}
	seen := map[string]bool{}
	var collect func(f protoreflect.FileDescriptor)
	collect = func(f protoreflect.FileDescriptor) {
		if seen[f.Path()] {
			return
		}
		seen[f.Path()] = true
		for i := 0; i < f.Imports().Len(); i++ {
			collect(f.Imports().Get(i))
		}
		req.ProtoFile = append(req.ProtoFile, protodesc.ToFileDescriptorProto(f))
	}
	for _, f := range files {
		collect(f)
	}
	return protogen.Options{}.New(req)
}

// generateAll mirrors the generation loop in runGenerate and returns the
// emitted files keyed by name.
func generateAll(t testing.TB, gen *protogen.Plugin, opts Options) map[string]string {
	t.Helper()
	emitted := map[string]bool{}
	for _, f := range gen.Files {
		if !f.Generate {
			continue
		}
		GenerateFile(gen, f, opts)
		dir := PackageDir(f)
		if !emitted[dir] {
			GenerateHelpers(gen, f, opts)
			emitted[dir] = true
		}
	}
	if opts.engine() == EngineSqlc {
		GenerateSqlcSharedQueries(gen, opts)
	}
	resp := gen.Response()
	if resp.Error != nil {
		t.Fatalf("generator error: %s", resp.GetError())
	}
	out := map[string]string{}
	for _, f := range resp.File {
		out[f.GetName()] = f.GetContent()
	}
	return out
}

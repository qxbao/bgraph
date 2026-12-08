package contract

import (
	"slices"
	"strings"
	"testing"

	"github.com/qxbao/bgraph/internal/tree"
)

func TestZeroAllocFastReturnWhenNoContractFiles(t *testing.T) {
	mt := tree.NewMapTree(map[string]string{
		"go.mod":             "module example.com/m\n\ngo 1.25\n",
		"pkg/a.go":           "package pkg\nfunc A() {}\n",
		"pkg/a_test.go":      "package pkg\n",
		"web/package.json":   `{"name":"web"}`,
		"web/src/index.ts":   "export const x = 1\n",
		"web/src/a.test.ts":  "console.log(1)\n",
		"config/app.yaml":    "env: prod\n",
		"queries/report.sql": "SELECT 1;\n", // non-migration non-schema SQL is not a contract spec
	})
	if HasContractFiles(nil, mt, mt) {
		t.Fatal("expected HasContractFiles=false")
	}
	if p := Analyze(mt, mt, nil); p != nil {
		t.Fatalf("expected Analyze=nil, got %+v", p)
	}
	allocs := testing.AllocsPerRun(100, func() {
		if HasContractFiles(nil, mt, mt) {
			t.Fatal("unexpected true")
		}
		if Analyze(mt, mt, nil) != nil {
			t.Fatal("unexpected non-nil pass")
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs on fast-return path, got %v", allocs)
	}
}

func TestIsContractFileClassification(t *testing.T) {
	cases := map[string]Kind{
		"proto/order.proto":                 KindProto,
		"api/openapi.yaml":                  KindOpenAPI,
		"api/OpenAPI-v3.yml":                KindOpenAPI,
		"docs/swagger.json":                 KindOpenAPI,
		"schema/api.graphql":                KindGraphQL,
		"schema/query.gql":                  KindGraphQL,
		"migrations/001_init.sql":           KindSQL,
		"services/db/migrate/2026_init.sql": KindSQL,
		"db/schema.sql":                     KindSQL,
		"schema.sql":                        KindSQL,
	}
	for p, want := range cases {
		got, ok := IsContractFile(p)
		if !ok || got != want {
			t.Errorf("IsContractFile(%q) = (%q, %v), want (%q, true)", p, got, ok, want)
		}
	}
	for _, non := range []string{
		"vendor/a.proto",
		"node_modules/pkg/openapi.json",
		"config/app.yaml",
		"scripts/query.sql",
		"src/app.go",
	} {
		if k, ok := IsContractFile(non); ok {
			t.Errorf("IsContractFile(%q) = (%q, true), want false", non, k)
		}
	}
}

func TestProtoParserEarlyCutoffAndFaults(t *testing.T) {
	base := `syntax = "proto3";
package shop;

// Order comment v1
message Order {
  string id = 1;
}

service OrderService {
  rpc CreateOrder(Order) returns (Order);
}
`
	commentOnly := `syntax = "proto3";
package shop;

/* Updated block comment */
// Another comment
message Order {
  string id = 1; // inline comment
}

service OrderService {
  rpc CreateOrder(Order) returns (Order);
}
`
	fieldEdited := strings.Replace(base, "string id = 1;", "string id = 1;\n  int64 total_cents = 2;", 1)

	rBase := ParseSpec("proto/order.proto", KindProto, []byte(base))
	rComment := ParseSpec("proto/order.proto", KindProto, []byte(commentOnly))
	rEdit := ParseSpec("proto/order.proto", KindProto, []byte(fieldEdited))

	if rBase.ParseErr != "" || rComment.ParseErr != "" || rEdit.ParseErr != "" {
		t.Fatalf("unexpected parse errors: base=%q comment=%q edit=%q", rBase.ParseErr, rComment.ParseErr, rEdit.ParseErr)
	}
	if rBase.SemanticHash != rComment.SemanticHash {
		t.Fatal("comment-only proto edit changed SemanticHash")
	}
	if rBase.SemanticHash == rEdit.SemanticHash {
		t.Fatal("semantic proto field edit did not change SemanticHash")
	}
	var ids []string
	for _, s := range rBase.Symbols {
		ids = append(ids, s.NodeID)
	}
	for _, want := range []string{"<proto:shop.Order>", "<proto:shop.OrderService>", "<proto:shop.OrderService.CreateOrder>"} {
		if !slices.Contains(ids, want) {
			t.Errorf("missing symbol %s in %v", want, ids)
		}
	}

	// Malformed proto -> ParseErr.
	if bad := ParseSpec("proto/bad.proto", KindProto, []byte("message Order { string id = 1;\n")); bad.ParseErr == "" {
		t.Error("unclosed proto message should produce ParseErr")
	}
	if bad := ParseSpec("proto/bad2.proto", KindProto, []byte("/* unterminated")); bad.ParseErr == "" {
		t.Error("unterminated proto block comment should produce ParseErr")
	}
}

func TestOpenAPIParserEarlyCutoffAndRefs(t *testing.T) {
	base := `openapi: "3.0.3"
info:
  title: Shop API
  version: "1.0.0"
  description: Old description
paths:
  /orders:
    post:
      operationId: createOrder
      summary: Create an order
      description: Creates a new order
      requestBody:
        content:
          application/json:
            schema:
              $ref: "#/components/schemas/OrderInput"
      responses:
        "200":
          description: OK
components:
  schemas:
    OrderInput:
      type: object
      description: Input payload
      example:
        sku: "ABC"
      properties:
        sku:
          type: string
`
	docOnly := strings.Replace(base, "Old description", "Brand new docs", 1)
	docOnly = strings.Replace(docOnly, "Create an order", "Updated summary", 1)
	docOnly = strings.Replace(docOnly, `sku: "ABC"`, `sku: "XYZ"`, 1)
	docOnly = "# top yaml comment\n" + docOnly

	semEdit := strings.Replace(base, "type: string", "type: integer", 1)

	rBase := ParseSpec("api/openapi.yaml", KindOpenAPI, []byte(base))
	rDoc := ParseSpec("api/openapi.yaml", KindOpenAPI, []byte(docOnly))
	rSem := ParseSpec("api/openapi.yaml", KindOpenAPI, []byte(semEdit))

	if rBase.ParseErr != "" || rDoc.ParseErr != "" || rSem.ParseErr != "" {
		t.Fatalf("unexpected parse errors: %q / %q / %q", rBase.ParseErr, rDoc.ParseErr, rSem.ParseErr)
	}
	if rBase.SemanticHash != rDoc.SemanticHash {
		t.Fatal("description/comment/example-only OpenAPI edit changed SemanticHash")
	}
	if rBase.SemanticHash == rSem.SemanticHash {
		t.Fatal("semantic OpenAPI schema type edit did not change SemanticHash")
	}
	if !slices.Contains(rBase.Refs["<openapi:createOrder>"], "<openapi:OrderInput>") {
		t.Errorf("expected internal ref createOrder -> OrderInput, got %v", rBase.Refs)
	}

	// External remote $ref -> DynamicRef.
	extRef := strings.Replace(base, `"#/components/schemas/OrderInput"`, `"https://example.com/schemas/order.yaml"`, 1)
	if rExt := ParseSpec("api/openapi.yaml", KindOpenAPI, []byte(extRef)); rExt.DynamicRef == "" {
		t.Error("external https $ref should set DynamicRef")
	}

	// Schema property literally named "description" MUST NOT be stripped as OpenAPI doc metadata!
	propBase := `openapi: "3.0.3"
info: { title: T, version: "1" }
components:
  responses:
    NotFound: { description: missing, content: { application/json: { schema: { type: string } } } }
  schemas:
    Item:
      type: object
      properties:
        description:
          type: string
          description: human doc for description field
`
	propDocOnly := strings.Replace(propBase, "human doc for description field", "new doc text", 1)
	propTypeEdit := strings.Replace(propBase, "properties:\n        description:\n          type: string", "properties:\n        description:\n          type: integer", 1)
	respEdit := strings.Replace(propBase, "schema: { type: string }", "schema: { type: object }", 1)
	p0 := ParseSpec("api/openapi.yaml", KindOpenAPI, []byte(propBase))
	pDoc := ParseSpec("api/openapi.yaml", KindOpenAPI, []byte(propDocOnly))
	pType := ParseSpec("api/openapi.yaml", KindOpenAPI, []byte(propTypeEdit))
	pResp := ParseSpec("api/openapi.yaml", KindOpenAPI, []byte(respEdit))
	if p0.SemanticHash != pDoc.SemanticHash {
		t.Fatal("nested doc description inside properties.description should early-cutoff")
	}
	if p0.SemanticHash == pType.SemanticHash {
		t.Fatal("type change on schema property literally named 'description' MUST NOT early-cutoff")
	}
	if p0.HeaderHash == pResp.HeaderHash {
		t.Fatal("components.responses semantic edit MUST change HeaderHash")
	}

	// Path-Item-level parameters/servers/x-* fold into every operation on that route; $ref-only Path Item sets UncoveredChange.
	piBase := `openapi: "3.0.3"
info: { title: T, version: "1" }
paths:
  /orders/{id}:
    parameters:
      - name: id
        in: path
        required: true
        schema: { type: string }
    get:
      operationId: getOrder
      responses: { "200": { description: ok } }
  /health:
    get:
      operationId: getHealth
      responses: { "200": { description: ok } }
`
	piParamEdit := strings.Replace(piBase, "schema: { type: string }", "schema: { type: integer }", 1)
	rPI0 := ParseSpec("api/openapi.yaml", KindOpenAPI, []byte(piBase))
	rPI1 := ParseSpec("api/openapi.yaml", KindOpenAPI, []byte(piParamEdit))
	hm0 := symbolHashMap(rPI0.Symbols)
	hm1 := symbolHashMap(rPI1.Symbols)
	if hm0["<openapi:getOrder>"] == hm1["<openapi:getOrder>"] {
		t.Fatal("Path-Item parameters edit MUST change <openapi:getOrder> hash")
	}
	if hm0["<openapi:getHealth>"] != hm1["<openapi:getHealth>"] {
		t.Fatal("Path-Item parameters edit on /orders/{id} should not alter unrelated /health operation hash")
	}
	refOnlyPI := `openapi: "3.0.3"
info: { title: T, version: "1" }
paths:
  /external:
    $ref: "#/components/pathItems/External"
`
	if rRefOnly := ParseSpec("api/openapi.yaml", KindOpenAPI, []byte(refOnlyPI)); !rRefOnly.UncoveredChange {
		t.Fatal("$ref-only Path Item with zero inline HTTP operations MUST set UncoveredChange=true")
	}

	// Malformed YAML -> ParseErr.
	if bad := ParseSpec("api/openapi.yaml", KindOpenAPI, []byte("openapi: [unclosed")); bad.ParseErr == "" {
		t.Error("malformed OpenAPI YAML should produce ParseErr")
	}
}

func TestGraphQLParserEarlyCutoffAndFaults(t *testing.T) {
	base := `
# Header comment
"""Order entity description"""
type Order {
  "Order identifier"
  id: ID!
  amount: Int!
}

type Query {
  getOrder(id: ID!): Order
  healthCheck: String
}
`
	docOnly := `
# Modified comment
"""Updated Order entity description"""
type Order {
  "Updated identifier description"
  id: ID!
  amount: Int!
}

type Query {
  getOrder(id: ID!): Order
  healthCheck: String
}
`
	semEdit := strings.Replace(base, "amount: Int!", "amount: Float!", 1)

	rBase := ParseSpec("schema/api.graphql", KindGraphQL, []byte(base))
	rDoc := ParseSpec("schema/api.graphql", KindGraphQL, []byte(docOnly))
	rSem := ParseSpec("schema/api.graphql", KindGraphQL, []byte(semEdit))

	if rBase.ParseErr != "" || rDoc.ParseErr != "" || rSem.ParseErr != "" {
		t.Fatalf("unexpected GraphQL errors: %q / %q / %q", rBase.ParseErr, rDoc.ParseErr, rSem.ParseErr)
	}
	if rBase.SemanticHash != rDoc.SemanticHash {
		t.Fatal("comment/description-only GraphQL edit changed SemanticHash")
	}
	if rBase.SemanticHash == rSem.SemanticHash {
		t.Fatal("semantic GraphQL field type edit did not change SemanticHash")
	}
	if bad := ParseSpec("schema/bad.graphql", KindGraphQL, []byte("type Order { id: ID!")); bad.ParseErr == "" {
		t.Error("unclosed GraphQL type should produce ParseErr")
	}
}

func TestSQLParserEarlyCutoffAndDynamicSQL(t *testing.T) {
	base := `-- Initial migration
CREATE TABLE public.orders (
  id BIGINT PRIMARY KEY,
  total INT NOT NULL
);
`
	commentOnly := `/* Block comment */
-- Changed line comment
CREATE TABLE public.orders (
  id BIGINT PRIMARY KEY,
  total INT NOT NULL
);
`
	semEdit := strings.Replace(base, "total INT NOT NULL", "total BIGINT NOT NULL", 1)

	rBase := ParseSpec("migrations/001_orders.sql", KindSQL, []byte(base))
	rCom := ParseSpec("migrations/001_orders.sql", KindSQL, []byte(commentOnly))
	rSem := ParseSpec("migrations/001_orders.sql", KindSQL, []byte(semEdit))

	if rBase.ParseErr != "" || rCom.ParseErr != "" || rSem.ParseErr != "" {
		t.Fatalf("unexpected SQL errors: %q / %q / %q", rBase.ParseErr, rCom.ParseErr, rSem.ParseErr)
	}
	if rBase.SemanticHash != rCom.SemanticHash {
		t.Fatal("comment-only SQL edit changed SemanticHash")
	}
	if rBase.SemanticHash == rSem.SemanticHash {
		t.Fatal("semantic SQL column type edit did not change SemanticHash")
	}
	if len(rBase.Symbols) != 1 || rBase.Symbols[0].NodeID != "<sql:orders>" {
		t.Fatalf("SQL symbols = %+v", rBase.Symbols)
	}

	// Dynamic SQL -> DynamicRef; ALTER TABLE RENAME -> UncoveredChange (fail-closed).
	if dyn := ParseSpec("migrations/002_dyn.sql", KindSQL, []byte("EXECUTE 'DROP TABLE orders';")); dyn.DynamicRef == "" {
		t.Error("EXECUTE dynamic SQL should set DynamicRef")
	}
	if ren := ParseSpec("migrations/004_ren.sql", KindSQL, []byte("ALTER TABLE orders RENAME TO archived_orders;")); !ren.UncoveredChange {
		t.Error("ALTER TABLE RENAME should set UncoveredChange (fail-closed)")
	}
	if bad := ParseSpec("migrations/003_bad.sql", KindSQL, []byte("CREATE TABLE orders (id INT;")); bad.ParseErr == "" {
		t.Error("unclosed SQL paren should produce ParseErr")
	}
}

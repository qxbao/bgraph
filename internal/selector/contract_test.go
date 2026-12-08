package selector_test

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/qxbao/bgraph/internal/eco"
	"github.com/qxbao/bgraph/internal/eco/golang"
	"github.com/qxbao/bgraph/internal/eco/jvm"
	"github.com/qxbao/bgraph/internal/eco/node"
	"github.com/qxbao/bgraph/internal/eco/python"
	"github.com/qxbao/bgraph/internal/model"
	"github.com/qxbao/bgraph/internal/scancache"
	"github.com/qxbao/bgraph/internal/selector"
	"github.com/qxbao/bgraph/internal/tree"
)

func selectPolyglot(base, head map[string]string, changed ...selector.Changed) model.Selection {
	return selector.Select(context.Background(), selector.Input{
		Base:     "b",
		Head:     "h",
		BaseTree: tree.NewMapTree(base),
		HeadTree: tree.NewMapTree(head),
		Changed:  changed,
		Ecos:     []eco.Ecosystem{golang.New(nil), jvm.New(nil), node.New(nil), python.New(nil)},
		Scanner:  scancache.New(),
	})
}

func copyMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func unitList(sel model.Selection) []string {
	var out []string
	for _, t := range sel.Tests {
		out = append(out, t.Unit)
	}
	slices.Sort(out)
	return out
}

func runPolyglot(baseTree, headTree tree.Tree, changed ...selector.Changed) selector.Result {
	return selector.Run(context.Background(), selector.Input{
		Base:     "b",
		Head:     "h",
		BaseTree: baseTree,
		HeadTree: headTree,
		Changed:  changed,
		Ecos:     []eco.Ecosystem{golang.New(nil), jvm.New(nil), node.New(nil), python.New(nil)},
		Scanner:  scancache.New(),
	})
}

func TestMicroscopeSkipsContractPassWhenNoSpecChanged(t *testing.T) {
	protoSrc := "syntax = \"proto3\";\npackage shop;\n\nmessage Order {\n  string id = 1;\n}\n"
	sqlSrc := "-- ledger\nCREATE TABLE order_ledger (\n  id BIGINT PRIMARY KEY\n);\n"
	specSrc := "openapi: \"3.0.3\"\ninfo:\n  title: API\n  version: \"1\"\npaths:\n  /orders:\n    post:\n      operationId: createOrder\n      responses:\n        \"200\":\n          description: ok\n"
	base := map[string]string{
		"proto/order.proto":             protoSrc,
		"db/schema.sql":                 sqlSrc,
		"shared/api-spec.yaml":          specSrc,
		"services/go.mod":               "module example.com/svc\n\ngo 1.25\n",
		"services/order/server.go":      "package order\nfunc Handle(o Order) string { return o.ID }\n",
		"services/order/server_test.go": "package order\nimport \"testing\"\nfunc TestOrder(t *testing.T) {}\n",
		"services/repo/store.go":        "package repo\nconst q = \"SELECT id FROM order_ledger\"\n",
		"services/repo/store_test.go":   "package repo\nimport \"testing\"\nfunc TestStore(t *testing.T) {}\n",
		"services/api/create.go":        "package api\nfunc CreateOrder() {}\n",
		"services/api/create_test.go":   "package api\nimport \"testing\"\nfunc TestCreate(t *testing.T) {}\n",
	}
	// api/openapi.yaml (a contract path) reads shared/api-spec.yaml (not a contract path by name) through a symbolic link.
	links := map[string]string{"api/openapi.yaml": "../shared/api-spec.yaml"}
	mod := func(p string) selector.Changed {
		return selector.Changed{Path: p, Status: 'M', OldMode: "100644", NewMode: "100644"}
	}
	trees := func(b, h map[string]string) (tree.Tree, tree.Tree) {
		return tree.NewMapTreeLinks(b, links), tree.NewMapTreeLinks(h, links)
	}

	// 1. A consumer edit with every spec untouched skips the contract pass (no file of the repository is scanned for
	// contract symbols) and selects exactly what the same edit selects when the pass runs.
	head := copyMap(base)
	head["services/order/server.go"] = "package order\nfunc Handle(o Order) string { return o.ID + \"x\" }\n"
	bt, ht := trees(base, head)
	skipped := runPolyglot(bt, ht, mod("services/order/server.go"))
	if !skipped.ContractSkipped {
		t.Fatal("consumer-only edit must skip the contract pass")
	}
	if got := unitList(skipped.Selection); !slices.Equal(got, []string{"go:services/order"}) {
		t.Fatalf("consumer-only edit selected %v, want [go:services/order]", got)
	}
	if len(skipped.Graph.Incoming("<proto:shop.Order>")) != 0 {
		t.Fatal("skipped contract pass must not add contract edges to the graph")
	}
	// Reference run: the same consumer edit plus a comment-only schema.sql edit forces the pass to run (early cutoff
	// contributes no seed), so tests, flags and reasons must match the skipped run exactly.
	headRef := copyMap(head)
	headRef["db/schema.sql"] = strings.Replace(sqlSrc, "-- ledger", "-- ledger (docs)", 1)
	bt, ht = trees(base, headRef)
	analyzed := runPolyglot(bt, ht, mod("services/order/server.go"), mod("db/schema.sql"))
	if analyzed.ContractSkipped {
		t.Fatal("a changed schema.sql must run the contract pass")
	}
	if len(analyzed.Graph.Incoming("<proto:shop.Order>")) == 0 {
		t.Fatal("reference run should carry contract edges")
	}
	if !reflect.DeepEqual(skipped.Selection.Tests, analyzed.Selection.Tests) || skipped.Selection.Scope != analyzed.Selection.Scope ||
		!reflect.DeepEqual(skipped.Selection.Widening, analyzed.Selection.Widening) {
		t.Fatalf("skipping the contract pass changed the selection:\nskipped:  scope=%s %+v\nanalyzed: scope=%s %+v",
			skipped.Selection.Scope, skipped.Selection.Tests, analyzed.Selection.Scope, analyzed.Selection.Tests)
	}

	// 2. Modified, deleted and added specs, and a non-contract file read through a contract-named symbolic link, all run it.
	headMod := copyMap(base)
	headMod["proto/order.proto"] = strings.Replace(protoSrc, "string id = 1;", "string id = 1;\n  int64 total = 2;", 1)
	headDel := copyMap(base)
	delete(headDel, "proto/order.proto")
	headAdd := copyMap(base)
	headAdd["proto/billing.proto"] = "syntax = \"proto3\";\npackage shop;\nmessage Bill {\n  string id = 1;\n}\n"
	headLink := copyMap(base)
	headLink["shared/api-spec.yaml"] = strings.Replace(specSrc, `"200":`, `"201":`, 1)
	for _, tc := range []struct {
		name string
		head map[string]string
		ch   selector.Changed
	}{
		{"modified proto", headMod, mod("proto/order.proto")},
		{"deleted proto", headDel, selector.Changed{Path: "proto/order.proto", Status: 'D', OldMode: "100644"}},
		{"added proto", headAdd, selector.Changed{Path: "proto/billing.proto", Status: 'A', NewMode: "100644"}},
		{"symlinked spec alias", headLink, mod("shared/api-spec.yaml")},
	} {
		bt, ht := trees(base, tc.head)
		if res := runPolyglot(bt, ht, tc.ch); res.ContractSkipped {
			t.Errorf("%s: contract pass must run", tc.name)
		}
	}
}

func TestMicroscopeProtoCrossEcosystemAndEarlyCutoff(t *testing.T) {
	protoBase := `syntax = "proto3";
package shop;

// Order message
message Order {
  string id = 1;
}

message Health {
  string status = 1;
}
`
	base := map[string]string{
		"proto/order.proto":                protoBase,
		"services/go.mod":                  "module example.com/svc\n\ngo 1.25\n",
		"services/order/server.go":         "package order\ntype Handler struct{}\nfunc Handle(o Order) string { return o.ID }\n",
		"services/order/server_test.go":    "package order\nimport \"testing\"\nfunc TestOrder(t *testing.T) {}\n",
		"services/health/health.go":        "package health\nfunc Check(h Health) string { return h.Status }\n",
		"services/health/health_test.go":   "package health\nimport \"testing\"\nfunc TestHealth(t *testing.T) {}\n",
		"services/billing/billing.go":      "package billing\nfunc Charge() int { return 1 }\n",
		"services/billing/billing_test.go": "package billing\nimport \"testing\"\nfunc TestBilling(t *testing.T) {}\n",
		"web/package.json":                 `{"name":"web","devDependencies":{"vitest":"^1.0.0"}}`,
		"web/src/order_client.ts":          "export interface Order { id: string }\nexport const sendOrder = (o: Order) => o.id\n",
		"web/src/order_client.test.ts":     "import { sendOrder } from './order_client'\nconsole.log(sendOrder)\n",
		"web/src/unrelated.ts":             "export const x = 1\n",
		"web/src/unrelated.test.ts":        "import { x } from './unrelated'\nconsole.log(x)\n",
	}

	// 1. Semantic edit to message Order selects Go order server + TS order client tests, skipping health + billing + unrelated TS!
	headSem := copyMap(base)
	headSem["proto/order.proto"] = strings.Replace(protoBase, "string id = 1;", "string id = 1;\n  int64 total = 2;", 1)
	sel := selectPolyglot(base, headSem, selector.Changed{Path: "proto/order.proto", Status: 'M', OldMode: "100644", NewMode: "100644"})
	if sel.Scope != model.TierGraph {
		t.Fatalf("expected TierGraph, got scope=%s widening=%+v", sel.Scope, sel.Widening)
	}
	want := []string{"go:services/order", "web/src/order_client.test.ts"}
	if got := unitList(sel); !slices.Equal(got, want) {
		t.Fatalf("proto Order edit selected %v, want %v", got, want)
	}

	// 2. Comment-only edit to proto/order.proto selects 0 tests (TierNone early cutoff)!
	headCom := copyMap(base)
	headCom["proto/order.proto"] = strings.Replace(protoBase, "// Order message", "// Updated Order docs only", 1)
	selCom := selectPolyglot(base, headCom, selector.Changed{Path: "proto/order.proto", Status: 'M', OldMode: "100644", NewMode: "100644"})
	if selCom.Scope != model.TierNone || len(selCom.Tests) != 0 {
		t.Fatalf("comment-only proto edit should select 0 tests, got scope=%s tests=%v widening=%+v", selCom.Scope, unitList(selCom), selCom.Widening)
	}

	// 3. Syntax error in proto/order.proto fails closed with schema_contract_widened (TierFull)!
	headBad := copyMap(base)
	headBad["proto/order.proto"] = "message Order { string id = 1;\n"
	selBad := selectPolyglot(base, headBad, selector.Changed{Path: "proto/order.proto", Status: 'M', OldMode: "100644", NewMode: "100644"})
	if selBad.Scope != model.TierFull || !slices.ContainsFunc(selBad.Widening, func(w model.Widening) bool {
		return w.Reason == model.ReasonSchemaContractWidened
	}) {
		t.Fatalf("malformed proto must widen with schema_contract_widened, got scope=%s widening=%+v", selBad.Scope, selBad.Widening)
	}

	// 4. Semantic edit to an unmatched proto symbol fails closed with schema_contract_widened (TierFull)!
	headUnmatched := copyMap(base)
	headUnmatched["proto/order.proto"] = protoBase + "\nmessage GhostUnmatched { string x = 1; }\n"
	selUnm := selectPolyglot(base, headUnmatched, selector.Changed{Path: "proto/order.proto", Status: 'M', OldMode: "100644", NewMode: "100644"})
	if selUnm.Scope != model.TierFull || !slices.ContainsFunc(selUnm.Widening, func(w model.Widening) bool {
		return w.Reason == model.ReasonSchemaContractWidened && strings.Contains(w.Detail, "GhostUnmatched")
	}) {
		t.Fatalf("unmatched proto symbol must widen fail-closed, got scope=%s widening=%+v", selUnm.Scope, selUnm.Widening)
	}

	// 5. Fail-closed fixture reader isolation (Hole 2b) + unmatched symbol fail-closed (Hole 2a):
	// With billing_test.go reading proto/order.proto via EdgeFixtureData:
	//   - Comment-only edit selects ONLY go:services/billing (must NOT leak into go:services/order or web!).
	//   - Semantic edit to Order selects go:services/billing + go:services/order + web/src/order_client.test.ts (NOT health!).
	//   - Unmatched symbol GhostUnmatched STILL widens TierFull (schema_contract_widened) — RoleTest fixture reader must NOT suppress TierFull!
	baseFix := copyMap(base)
	baseFix["services/billing/billing_test.go"] = "package billing\nimport \"testing\"\nfunc TestBilling(t *testing.T) { _ = \"../../proto/order.proto\" }\n"
	headFixDoc := copyMap(baseFix)
	headFixDoc["proto/order.proto"] = strings.Replace(protoBase, "// Order message", "// Doc tweak", 1)
	selFixDoc := selectPolyglot(baseFix, headFixDoc, selector.Changed{Path: "proto/order.proto", Status: 'M', OldMode: "100644", NewMode: "100644"})
	if want := []string{"go:services/billing"}; !slices.Equal(unitList(selFixDoc), want) {
		t.Fatalf("comment-only proto edit with fixture reader leaked beyond billing: got %v, want %v", unitList(selFixDoc), want)
	}
	headFixOrder := copyMap(baseFix)
	headFixOrder["proto/order.proto"] = strings.Replace(protoBase, "string id = 1;", "string id = 1;\n  int64 total = 2;", 1)
	selFixOrder := selectPolyglot(baseFix, headFixOrder, selector.Changed{Path: "proto/order.proto", Status: 'M', OldMode: "100644", NewMode: "100644"})
	if want := []string{"go:services/billing", "go:services/order", "web/src/order_client.test.ts"}; !slices.Equal(unitList(selFixOrder), want) {
		t.Fatalf("Order edit with fixture reader: got %v, want %v", unitList(selFixOrder), want)
	}
	headFixUnmatched := copyMap(baseFix)
	headFixUnmatched["proto/order.proto"] = protoBase + "\nmessage GhostUnmatched { string x = 1; }\n"
	selFixUnm := selectPolyglot(baseFix, headFixUnmatched, selector.Changed{Path: "proto/order.proto", Status: 'M', OldMode: "100644", NewMode: "100644"})
	if selFixUnm.Scope != model.TierFull || !slices.ContainsFunc(selFixUnm.Widening, func(w model.Widening) bool {
		return w.Reason == model.ReasonSchemaContractWidened && strings.Contains(w.Detail, "GhostUnmatched")
	}) {
		t.Fatalf("fixture reader must NOT suppress TierFull on GhostUnmatched: got scope=%s widening=%+v", selFixUnm.Scope, selFixUnm.Widening)
	}
}

func TestMicroscopeOpenAPIGraphQLAndSQLCrossEcosystem(t *testing.T) {
	openapiBase := `openapi: "3.0.3"
info:
  title: API
  version: "1.0.0"
paths:
  /orders:
    post:
      operationId: createOrder
      description: Create order
      responses:
        "200":
          description: ok
`
	gqlBase := `"""User profile"""
type UserProfile {
  id: ID!
  email: String!
}
`
	sqlBase := `-- order_ledger schema
CREATE TABLE order_ledger (
  id BIGINT PRIMARY KEY,
  status TEXT NOT NULL
);
`
	base := map[string]string{
		"api/openapi.yaml":            openapiBase,
		"schema/api.graphql":          gqlBase,
		"migrations/001_orders.sql":   sqlBase,
		"backend/go.mod":              "module example.com/be\n\ngo 1.25\n",
		"backend/api/handler.go":      "package api\nfunc CreateOrder() {}\n",
		"backend/api/handler_test.go": "package api\nimport \"testing\"\nfunc TestAPI(t *testing.T) {}\n",
		"backend/repo/store.go":       "package repo\nconst q = \"SELECT id FROM order_ledger\"\n",
		"backend/repo/store_test.go":  "package repo\nimport \"testing\"\nfunc TestStore(t *testing.T) {}\n",
		"backend/other/other.go":      "package other\nfunc Ping() {}\n",
		"backend/other/other_test.go": "package other\nimport \"testing\"\nfunc TestOther(t *testing.T) {}\n",
		"web/package.json":            `{"name":"web","devDependencies":{"vitest":"^1.0.0"}}`,
		"web/src/api.ts":              "export async function createOrder() { return fetch('/orders') }\n",
		"web/src/api.test.ts":         "import { createOrder } from './api'\nconsole.log(createOrder)\n",
		"web/src/profile.ts":          "export interface UserProfile { id: string; email: string }\n",
		"web/src/profile.test.ts":     "import type { UserProfile } from './profile'\nconst u: UserProfile = {id:'1',email:'a'}\nconsole.log(u)\n",
		"py/pyproject.toml":           "[project]\nname = \"svc\"\nversion = \"1\"\n",
		"py/svc/__init__.py":          "",
		"py/svc/profile.py":           "class UserProfile:\n    pass\n",
		"py/svc/orders_repo.py":       "SQL = 'SELECT * FROM order_ledger'\n",
		"py/tests/test_profile.py":    "from svc.profile import UserProfile\ndef test_p(): assert UserProfile\n",
		"py/tests/test_orders.py":     "from svc.orders_repo import SQL\ndef test_o(): assert SQL\n",
		"py/tests/test_unrelated.py":  "def test_u(): assert True\n",
	}

	// 1. OpenAPI semantic edit to createOrder -> Go api + TS api tests ONLY!
	headOA := copyMap(base)
	headOA["api/openapi.yaml"] = strings.Replace(openapiBase, `"200":`, `"201":`, 1)
	selOA := selectPolyglot(base, headOA, selector.Changed{Path: "api/openapi.yaml", Status: 'M', OldMode: "100644", NewMode: "100644"})
	if want := []string{"go:backend/api", "web/src/api.test.ts"}; !slices.Equal(unitList(selOA), want) {
		t.Fatalf("OpenAPI createOrder edit = %v, want %v (scope=%s widening=%+v)", unitList(selOA), want, selOA.Scope, selOA.Widening)
	}
	// OpenAPI description-only edit -> 0 tests!
	headOADoc := copyMap(base)
	headOADoc["api/openapi.yaml"] = strings.Replace(openapiBase, "Create order", "Create order v2 docs", 1)
	selOADoc := selectPolyglot(base, headOADoc, selector.Changed{Path: "api/openapi.yaml", Status: 'M', OldMode: "100644", NewMode: "100644"})
	if selOADoc.Scope != model.TierNone || len(selOADoc.Tests) != 0 {
		t.Fatalf("OpenAPI doc-only edit should select 0 tests, got %v", unitList(selOADoc))
	}

	// 2. GraphQL edit to UserProfile -> TS profile + Python profile tests ONLY!
	headGQL := copyMap(base)
	headGQL["schema/api.graphql"] = strings.Replace(gqlBase, "email: String!", "email: String!\n  role: String!", 1)
	selGQL := selectPolyglot(base, headGQL, selector.Changed{Path: "schema/api.graphql", Status: 'M', OldMode: "100644", NewMode: "100644"})
	if want := []string{"py/tests/test_profile.py", "web/src/profile.test.ts"}; !slices.Equal(unitList(selGQL), want) {
		t.Fatalf("GraphQL UserProfile edit = %v, want %v (scope=%s widening=%+v)", unitList(selGQL), want, selGQL.Scope, selGQL.Widening)
	}
	// GraphQL description-only edit -> 0 tests!
	headGQLDoc := copyMap(base)
	headGQLDoc["schema/api.graphql"] = strings.Replace(gqlBase, "User profile", "Updated User profile doc", 1)
	selGQLDoc := selectPolyglot(base, headGQLDoc, selector.Changed{Path: "schema/api.graphql", Status: 'M', OldMode: "100644", NewMode: "100644"})
	if selGQLDoc.Scope != model.TierNone || len(selGQLDoc.Tests) != 0 {
		t.Fatalf("GraphQL doc-only edit should select 0 tests, got %v", unitList(selGQLDoc))
	}

	// 3. SQL edit to orders table -> Go repo + Python orders tests ONLY!
	headSQL := copyMap(base)
	headSQL["migrations/001_orders.sql"] = strings.Replace(sqlBase, "status TEXT NOT NULL", "status TEXT NOT NULL,\n  currency TEXT", 1)
	selSQL := selectPolyglot(base, headSQL, selector.Changed{Path: "migrations/001_orders.sql", Status: 'M', OldMode: "100644", NewMode: "100644"})
	if want := []string{"go:backend/repo", "py/tests/test_orders.py"}; !slices.Equal(unitList(selSQL), want) {
		t.Fatalf("SQL orders edit = %v, want %v (scope=%s widening=%+v)", unitList(selSQL), want, selSQL.Scope, selSQL.Widening)
	}
	// SQL comment-only edit -> 0 tests!
	headSQLDoc := copyMap(base)
	headSQLDoc["migrations/001_orders.sql"] = strings.Replace(sqlBase, "-- order_ledger schema", "-- updated SQL comment", 1)
	selSQLDoc := selectPolyglot(base, headSQLDoc, selector.Changed{Path: "migrations/001_orders.sql", Status: 'M', OldMode: "100644", NewMode: "100644"})
	if selSQLDoc.Scope != model.TierNone || len(selSQLDoc.Tests) != 0 {
		t.Fatalf("SQL comment-only edit should select 0 tests, got %v", unitList(selSQLDoc))
	}

	// 4. Dynamic SQL fails closed with schema_contract_widened!
	headSQLDyn := copyMap(base)
	headSQLDyn["migrations/001_orders.sql"] = sqlBase + "\nEXECUTE 'ALTER TABLE order_ledger ADD COLUMN x INT';\n"
	selSQLDyn := selectPolyglot(base, headSQLDyn, selector.Changed{Path: "migrations/001_orders.sql", Status: 'M', OldMode: "100644", NewMode: "100644"})
	if selSQLDyn.Scope != model.TierFull || !slices.ContainsFunc(selSQLDyn.Widening, func(w model.Widening) bool {
		return w.Reason == model.ReasonSchemaContractWidened
	}) {
		t.Fatalf("dynamic SQL must widen with schema_contract_widened, got scope=%s widening=%+v", selSQLDyn.Scope, selSQLDyn.Widening)
	}

	// 5. Transitive spec-to-spec import with zero real code consumers must fail closed (schema_contract_widened).
	orphanBase := copyMap(base)
	orphanBase["proto/common.proto"] = "syntax = \"proto3\";\npackage common;\nmessage Money { int64 units = 1; }\n"
	orphanBase["proto/orphan.proto"] = "syntax = \"proto3\";\npackage orphan;\nimport \"common.proto\";\nmessage UnusedBill { common.Money total = 1; }\n"
	orphanHead := copyMap(orphanBase)
	orphanHead["proto/common.proto"] = "syntax = \"proto3\";\npackage common;\nmessage Money { int64 units = 1; string currency = 2; }\n"
	selOrphan := selectPolyglot(orphanBase, orphanHead, selector.Changed{Path: "proto/common.proto", Status: 'M', OldMode: "100644", NewMode: "100644"})
	if selOrphan.Scope != model.TierFull || !slices.ContainsFunc(selOrphan.Widening, func(w model.Widening) bool {
		return w.Reason == model.ReasonSchemaContractWidened
	}) {
		t.Fatalf("spec-only dependent chain with zero real consumers must widen, got scope=%s widening=%+v", selOrphan.Scope, selOrphan.Widening)
	}

	// 6. OpenAPI Path-Item-level parameters edited alongside another operation MUST select consumers of BOTH routes!
	piSpec := `openapi: "3.0.3"
info:
  title: API
  version: "1.0.0"
paths:
  /orders/{id}:
    parameters:
      - name: id
        in: path
        required: true
        schema:
          type: string
    get:
      operationId: createOrder
      responses:
        "200":
          description: ok
  /health:
    get:
      operationId: pingHealth
      responses:
        "200":
          description: ok
`
	piBase := copyMap(base)
	piBase["api/openapi.yaml"] = piSpec
	piBase["backend/other/other.go"] = "package other\nfunc PingHealth() {}\n"
	piHead := copyMap(piBase)
	// Edit Path-Item parameter under /orders/{id} AND response code under /health:
	piHead["api/openapi.yaml"] = `openapi: "3.0.3"
info:
  title: API
  version: "1.0.0"
paths:
  /orders/{id}:
    parameters:
      - name: id
        in: path
        required: true
        schema:
          type: integer
    get:
      operationId: createOrder
      responses:
        "200":
          description: ok
  /health:
    get:
      operationId: pingHealth
      responses:
        "204":
          description: ok
`
	selPI := selectPolyglot(piBase, piHead, selector.Changed{Path: "api/openapi.yaml", Status: 'M', OldMode: "100644", NewMode: "100644"})
	if want := []string{"go:backend/api", "go:backend/other", "web/src/api.test.ts"}; !slices.Equal(unitList(selPI), want) {
		t.Fatalf("Path-Item parameters + /health edit = %v, want %v (scope=%s widening=%+v)", unitList(selPI), want, selPI.Scope, selPI.Widening)
	}

	// 7. Polyglot Maven + TS monorepo: Maven implicit ownership of api/openapi.yaml MUST NOT suppress TierFull on unmatched route!
	polyMaven := map[string]string{
		"pom.xml":              "<project><modelVersion>4.0.0</modelVersion><groupId>org.ex</groupId><artifactId>root</artifactId><version>1</version><packaging>pom</packaging><modules><module>api</module></modules></project>\n",
		"api/pom.xml":          "<project><modelVersion>4.0.0</modelVersion><parent><groupId>org.ex</groupId><artifactId>root</artifactId><version>1</version></parent><artifactId>api</artifactId></project>\n",
		"api/openapi.yaml":     openapiBase,
		"web/package.json":     `{"name":"web","devDependencies":{"vitest":"^1.0.0"}}`,
		"web/src/unmatched.ts": "export const x = 1\n",
		"web/src/app.test.ts":  "import { x } from './unmatched'\nconsole.log(x)\n",
	}
	polyMavenHead := copyMap(polyMaven)
	polyMavenHead["api/openapi.yaml"] = strings.Replace(openapiBase, `"200":`, `"201":`, 1)
	selPM := selectPolyglot(polyMaven, polyMavenHead, selector.Changed{Path: "api/openapi.yaml", Status: 'M', OldMode: "100644", NewMode: "100644"})
	if selPM.Scope != model.TierFull || !slices.ContainsFunc(selPM.Widening, func(w model.Widening) bool {
		return w.Reason == model.ReasonSchemaContractWidened
	}) {
		t.Fatalf("polyglot Maven+TS unmatched OpenAPI op must widen fail-closed, got scope=%s widening=%+v", selPM.Scope, selPM.Widening)
	}
}

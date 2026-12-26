// SPDX-License-Identifier: AGPL-3.0-or-later
package handler

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/oapi-codegen/nullable"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/handler/supplier"
)

// TestAccountFieldSpecsMatchGeneratedPatch 是**契约与声明表的漂移门**：写面字段
// 的唯一事实来源是 domain 的声明表，而对外契约由 openapi 生成到
// AccountConfigPatch。二者一旦漂移（契约加了字段而表没加，或反之），字段的
// 类别（身份/配置）就无人声明 ⇒ 该字段既不推进 K 也不参与失效，静默变成
// 陈旧读。本用例按符号解析生成文件，机械断言两侧字段集相等。
func TestAccountFieldSpecsMatchGeneratedPatch(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "api.gen.go", nil, 0)
	require.NoError(t, err, "parse generated contract")

	var patch *ast.StructType
	ast.Inspect(file, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok || ts.Name.Name != "AccountConfigPatch" {
			return true
		}
		st, ok := ts.Type.(*ast.StructType)
		if ok {
			patch = st
		}
		return false
	})
	require.NotNil(t, patch, "AccountConfigPatch must exist in the generated contract")

	contractFields := make([]string, 0, len(patch.Fields.List))
	var proxyKeys []string
	for _, f := range patch.Fields.List {
		require.NotNil(t, f.Tag, "contract field %v has no tag", f.Names)
		tag, err := strconv.Unquote(f.Tag.Value)
		require.NoError(t, err)
		name, optional := strings.CutSuffix(reflect.StructTag(tag).Get("json"), ",omitempty")
		require.NotEmpty(t, name, "contract field %v has no json tag", f.Names)
		require.True(t, optional, "%s must be optional in PATCH", name)
		if name == "proxy_id" || name == "proxy_ids" {
			proxyKeys = append(proxyKeys, name)
			continue
		}
		contractFields = append(contractFields, name)
	}
	// 两个 wire 键各恰一次，才可折叠为同一个身份字段 FieldProxyID。
	require.ElementsMatch(t, []string{"proxy_id", "proxy_ids"}, proxyKeys)
	contractFields = append(contractFields, "proxy_id")

	declared := make([]string, 0, len(domain.AccountFieldSpecs()))
	for _, spec := range domain.AccountFieldSpecs() {
		declared = append(declared, spec.Name)
	}
	sort.Strings(contractFields)
	sort.Strings(declared)
	require.Equal(t, declared, contractFields,
		"declared account fields must match the generated write contract exactly")
}

// 数组长度、唯一性和非空约束不会全反映在 Go 类型上，直接校验共享契约。
func TestOpenAPIProxyIDsContract(t *testing.T) {
	raw, err := os.ReadFile("../../openapi/openapi.yaml")
	require.NoError(t, err)
	var doc struct {
		Components struct{ Schemas map[string]map[string]any }
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc))
	schemas := doc.Components.Schemas
	ids := schemas["AccountProxyIDs"]
	require.Equal(t, "array", ids["type"])
	require.NotEqual(t, true, ids["nullable"])
	require.Equal(t, 0, ids["minItems"])
	require.Equal(t, 16, ids["maxItems"])
	require.Equal(t, true, ids["uniqueItems"])
	require.Equal(t, map[string]any{"type": "integer", "format": "int64", "minimum": 1}, ids["items"])

	idsRef := map[string]any{"$ref": "#/components/schemas/AccountProxyIDs"}
	input := schemas["AccountProxyIDsInput"]
	require.Equal(t, []any{idsRef}, input["oneOf"])
	require.NotEqual(t, true, input["nullable"])
	for _, name := range []string{
		"AccountConfigPatch", "SupplierCodexOAuthImportBody", "SupplierCodexPATImportBody",
		"SupplierCodexDeviceLoginCompleteBody", "SupplierSIWCLoginStart", "SupplierSIWCLoginCompleteBody",
	} {
		schema := schemas[name]
		required, _ := schema["required"].([]any)
		require.NotContains(t, required, "proxy_ids", name)
		props := schema["properties"].(map[string]any)
		require.Contains(t, props, "proxy_id", name)
		require.Equal(t, map[string]any{"$ref": "#/components/schemas/AccountProxyIDsInput"}, props["proxy_ids"], name)
	}

	account := schemas["Account"]
	require.Subset(t, account["required"], []any{"proxy_id", "proxy_name", "proxy_ids", "proxy_names"})
	props := account["properties"].(map[string]any)
	require.Equal(t, true, props["proxy_id"].(map[string]any)["nullable"])
	require.Equal(t, true, props["proxy_name"].(map[string]any)["nullable"])
	require.Equal(t, idsRef, props["proxy_ids"])
	names := props["proxy_names"].(map[string]any)
	require.Equal(t, "array", names["type"])
	require.NotEqual(t, true, names["nullable"])
	require.Equal(t, 0, names["minItems"])
	require.Equal(t, 16, names["maxItems"])
	require.Equal(t, map[string]any{"type": "string"}, names["items"])
}

func TestGeneratedProxyIDsContract(t *testing.T) {
	field := func(model any, name, tag string, want any) {
		t.Helper()
		typ := reflect.TypeOf(model)
		f, ok := typ.FieldByName(name)
		require.True(t, ok, "%v missing %s", typ, name)
		require.Equal(t, tag, f.Tag.Get("json"), "%v.%s", typ, name)
		require.True(t, f.Type.AssignableTo(reflect.TypeOf(want)), "%v.%s: got %v, want %T", typ, name, f.Type, want)
	}
	for _, body := range []any{
		PostAccountsJSONRequestBody{}, supplier.PostSupplierAccountsJSONRequestBody{},
		PatchAccountsIdJSONRequestBody{}, supplier.PatchSupplierAccountsIdJSONRequestBody{},
		PostAccountsBatchUpdateJSONRequestBody{}.Fields, supplier.PostSupplierAccountsBatchUpdateJSONRequestBody{}.Fields,
		PostAccountsBatchImportCodexOauthJSONRequestBody{}, supplier.PostSupplierAccountsBatchImportCodexOauthJSONRequestBody{},
		PostAccountsBatchImportCodexPatJSONRequestBody{}, supplier.PostSupplierAccountsBatchImportCodexPatJSONRequestBody{},
		PostAccountsCodexDeviceLoginCompleteJSONRequestBody{}, supplier.PostSupplierAccountsCodexDeviceLoginCompleteJSONRequestBody{},
		PostAccountsCodexSiwcLoginJSONRequestBody{}, supplier.PostSupplierAccountsCodexSiwcLoginJSONRequestBody{},
		PostAccountsCodexSiwcLoginCompleteJSONRequestBody{}, supplier.PostSupplierAccountsCodexSiwcLoginCompleteJSONRequestBody{},
	} {
		// 普通切片和切片指针都会把显式 null 和缺席解成 nil，无法拒绝前者。
		field(body, "ProxyIds", "proxy_ids,omitempty", nullable.Nullable[[]int64]{})
	}
	field(AccountListResponse{}, "Rows", "rows", []AccountView{})
	field(supplier.AccountListResponse{}, "Rows", "rows", []supplier.AccountView{})
	for _, view := range []any{Account{}, AccountView{}, supplier.Account{}, supplier.AccountView{}} {
		field(view, "ProxyIds", "proxy_ids", []int64{})
		field(view, "ProxyNames", "proxy_names", []string{})
		field(view, "ProxyId", "proxy_id", (*int64)(nil))
		field(view, "ProxyName", "proxy_name", (*string)(nil))
	}
	for _, pending := range []any{SIWCLoginPending{}, supplier.SIWCLoginPending{}} {
		for _, name := range []string{"ProxyId", "ProxyIds"} {
			_, ok := reflect.TypeOf(pending).FieldByName(name)
			require.False(t, ok, "%T must not retain %s", pending, name)
		}
	}
}

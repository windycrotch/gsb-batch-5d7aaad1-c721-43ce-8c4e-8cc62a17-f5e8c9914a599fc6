package generate

import (
	"fmt"
	"strings"
	"testing"

	"github.com/zclconf/go-cty/cty"
)

// func TestGenerateColumns(t *testing.T) {
// 	schema, err := ParseV2("../test")
// 	if err != nil {
// 		t.Fatal(err)
// 	}

// 	var cols []*Column
// 	for _, s := range schema.Contracts {
// 		c, err := GenerateColumns(*s)
// 		if err != nil {
// 			t.Fatal(err)
// 		}

// 		cols = append(cols, c...)
// 	}

// 	for _, col := range cols {
// 		fmt.Println(col)
// 	}
// }

// func TestGenerateDDL(t *testing.T) {
// 	schema, err := ParseV2("../test")
// 	if err != nil {
// 		t.Fatal(err)
// 	}

// 	for _, s := range schema.Contracts {
// 		ddl, err := GenerateCreateDDL(*s)
// 		if err != nil {
// 			t.Fatal(err)
// 		}

// 		fmt.Println(ddl)
// 	}
// }

func TestGenerateInsertSQL(t *testing.T) {
	m := map[string]string{
		"timestamp":   "1650246095",
		"blocknumber": "10000279",
		"chain":       "arbitrum",
		"contract":    "0x905dfCD5649217c42684f23958568e533C711Aa3",
		"amount0In":   "0",
		"amount1In":   "2000000",
		"amount0Out":  "666273506300276",
		"amount1Out":  "0",
	}

	ddl := GenerateInsertSQL("eth_usdc_swaps", m)

	fmt.Println(ddl)
}

func TestGenerateCreateDDLDoesNotDropTable(t *testing.T) {
	cols := map[string]cty.Value{
		"blocknumber": cty.NumberIntVal(1),
		"tx_hash":     cty.StringVal("0xabc"),
	}

	ddl, err := GenerateCreateDDL("eth_usdc_swaps", cols)
	if err != nil {
		t.Fatalf("GenerateCreateDDL: %v", err)
	}

	// Resumable runs must never wipe previously confirmed rows.
	if strings.Contains(strings.ToUpper(ddl), "DROP TABLE") {
		t.Fatalf("DDL must not drop an existing table, got:\n%s", ddl)
	}

	if !strings.Contains(ddl, "CREATE TABLE IF NOT EXISTS eth_usdc_swaps") {
		t.Fatalf("DDL should use CREATE TABLE IF NOT EXISTS, got:\n%s", ddl)
	}
}

func TestGenerateCreateDDLIdempotentShape(t *testing.T) {
	cols := map[string]cty.Value{
		"blocknumber": cty.NumberIntVal(1),
	}

	first, err := GenerateCreateDDL("q", cols)
	if err != nil {
		t.Fatalf("first DDL: %v", err)
	}

	second, err := GenerateCreateDDL("q", cols)
	if err != nil {
		t.Fatalf("second DDL: %v", err)
	}

	if first != second {
		t.Fatalf("DDL generation must be deterministic:\n%s\n---\n%s", first, second)
	}
}

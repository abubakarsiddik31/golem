package docextract

import "testing"

func TestODTTableBudget(t *testing.T) {
	table := odtTableFrame{rows: [][]string{{"A|B", "C"}, {"D\nE"}}}
	var remaining int64 = 43 // padded rows, separator and escaped cell contents
	if err := table.chargeTable(&remaining); err != nil || remaining != 2 {
		t.Fatalf("remaining = %d, err = %v", remaining, err)
	}
	if err := table.chargeTable(&remaining); err == nil {
		t.Fatal("expected the second table to exceed the shared budget")
	}
}

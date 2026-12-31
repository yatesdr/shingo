package www

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"
)

// TestReadXLSXRows_ReadsWhatExcelShows: a part number typed into Excel is a
// number cell, and the import takes the text Excel shows for it: every digit of
// a long one, and the leading zeros a cell format puts there.
func TestReadXLSXRows_ReadsWhatExcelShows(t *testing.T) {
	t.Parallel()
	f := excelize.NewFile()
	defer f.Close()
	padded := "00000000"
	style, err := f.NewStyle(&excelize.Style{CustomNumFmt: &padded})
	if err != nil {
		t.Fatal(err)
	}
	for cell, v := range map[string]any{
		"A1": "Part", "B1": "Qty",
		"A2": 68512345, "B2": 1200,
		"A3": 123456789012, "B3": 1.5,
		"A4": 1200, "B4": " 0012 ",
		"B6": 7,
	} {
		if err := f.SetCellValue("Sheet1", cell, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.SetCellStyle("Sheet1", "A4", "A4", style); err != nil {
		t.Fatal(err)
	}
	var file bytes.Buffer
	if err := f.Write(&file); err != nil {
		t.Fatal(err)
	}
	got, err := readXLSXRows(&file)
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"Part", "Qty"}, {"68512345", "1200"}, {"123456789012", "1.5"}, {"00001200", " 0012 "}, nil, {"", "7"}}
	if !slices.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Errorf("rows\n got %q\nwant %q", got, want)
	}
	if _, err := readXLSXRows(strings.NewReader("Part,Qty\n1,2\n")); err == nil {
		t.Error("a CSV file named .xlsx read as a workbook")
	}
}

package tools

import (
	"archive/zip"
	"encoding/csv"
	"encoding/xml"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
)

// Données tabulaires de calculate (OUT-41) : CSV, TSV, TXT, XLSX, XLSM. Une cellule est
// une chaîne, ou nil (cellule absente).

func trimPy(s string) string { return strings.TrimFunc(s, unicode.IsSpace) }

// toNumber : conversion tolérante des exports réels (« 1 234,56 € ») (`calc.py:41-59`).
func toNumber(cell any) (float64, bool) {
	s, ok := cell.(string)
	if !ok {
		return 0, false
	}
	s = strings.NewReplacer(string(rune(0x202F)), "", string(rune(0xA0)), "", " ", "", "€", "", "$", "", "£", "").Replace(trimPy(s)) // U+202F, U+00A0, espace
	if s == "" {
		return 0, false
	}
	if strings.Count(s, ",") == 1 {
		s = strings.ReplaceAll(strings.ReplaceAll(s, ".", ""), ",", ".")
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil && !math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func pyCellStr(cell any) string {
	if cell == nil {
		return "None"
	}
	return cell.(string)
}

func (c *calc) column(name string) (*column, error) {
	wanted := strings.ToLower(trimPy(name))
	for i, h := range c.headers {
		if strings.ToLower(h) == wanted {
			col := &column{name: h, values: make([]any, len(c.rows))}
			for r, row := range c.rows {
				if i < len(row) {
					col.values[r] = row[i]
				}
			}
			return col, nil
		}
	}
	return nil, Errorf("colonne inconnue : %s (colonnes du fichier : %s)", pyStrRepr(name), strings.Join(c.headers, ", "))
}

func applyWhere(headers []string, rows [][]any, raw any) ([][]any, error) {
	bad := Errorf("`where` attend {\"column\": \"...\", \"equals\": \"...\"}")
	where, ok := raw.(map[string]any)
	if !ok {
		return nil, bad
	}
	target, hasEquals := where["equals"]
	colName := trimPy(queryValue(where["column"]))
	if where["column"] == nil {
		colName = ""
	}
	if colName == "" || !hasEquals {
		return nil, bad
	}
	ref, err := (&calc{headers: headers, rows: rows}).column(colName)
	if err != nil {
		return nil, err
	}
	idx := 0
	for i, h := range headers {
		if h == ref.name {
			idx = i
			break
		}
	}
	tStr := queryValue(target)
	tNum, tIsNum := toNumber(tStr)
	if _, isStr := target.(string); !isStr && target != nil {
		if f, _, ok := number(target); ok {
			tNum, tIsNum = f, true
		}
	}
	tLow := strings.ToLower(trimPy(tStr))
	var out [][]any
	for _, r := range rows {
		var cell any
		if idx < len(r) {
			cell = r[idx]
		}
		cNum, cIsNum := toNumber(cell)
		if (tIsNum && cIsNum && cNum == tNum) || strings.ToLower(trimPy(pyCellStr(cell))) == tLow {
			out = append(out, r)
		}
	}
	return out, nil
}

// loadTable rend (en-têtes, lignes) ; lignes vides retirées, première = en-têtes.
func loadTable(path string) ([]string, [][]any, error) {
	var rows [][]any
	switch ext := strings.ToLower(filepath.Ext(path)); ext {
	case ".xlsx", ".xlsm":
		var err error
		if rows, err = readXLSX(path); err != nil {
			return nil, nil, Errorf("xlsx illisible : %s", err)
		}
	case ".csv", ".tsv", ".txt":
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, nil, Errorf("fichier illisible : %s", err)
		}
		text := string([]rune(strings.TrimPrefix(string(data), string(rune(0xFEFF)))))
		r := csv.NewReader(strings.NewReader(text))
		r.Comma = sniffDelimiter(text)
		r.LazyQuotes = true
		r.FieldsPerRecord = -1
		for {
			rec, err := r.Read()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, nil, Errorf("fichier illisible : %s", err)
			}
			row := make([]any, len(rec))
			for i, v := range rec {
				row[i] = v
			}
			rows = append(rows, row)
		}
	default:
		return nil, nil, Errorf("format non supporté : %s (CSV, TSV ou XLSX)", ext)
	}
	var kept [][]any
	for _, r := range rows {
		for _, c := range r {
			if c != nil && c != "" {
				kept = append(kept, r)
				break
			}
		}
	}
	if len(kept) == 0 {
		return nil, nil, Errorf("fichier vide")
	}
	headers := make([]string, len(kept[0]))
	for i, h := range kept[0] {
		if h != nil {
			headers[i] = trimPy(h.(string))
		}
	}
	return headers, kept[1:], nil
}

// sniffDelimiter choisit le délimiteur parmi ; , et tabulation sur les 4096 premiers
// caractères, comme csv.Sniffer : compte par ligne le plus fréquent, cohérence
// abaissée de 1,0 à 0,9, préférence , puis tabulation puis ; ; sinon virgule.
// ponytail: sans la détection par guillemets du Sniffer ; à ajouter si un export
// réel la met en défaut.
func sniffDelimiter(text string) rune {
	sample := []rune(text)
	cut := len(sample) > 4096
	if cut {
		sample = sample[:4096]
	}
	lines := strings.Split(strings.ReplaceAll(string(sample), "\r\n", "\n"), "\n")
	if cut && len(lines) > 1 {
		lines = lines[:len(lines)-1]
	}
	var kept []string
	for _, l := range lines {
		if l != "" {
			kept = append(kept, l)
		}
	}
	if len(kept) == 0 {
		return ','
	}
	type stat struct {
		mode int
		freq float64
	}
	stats := map[rune]stat{}
	for _, d := range []rune{',', '\t', ';'} {
		counts := map[int]int{}
		for _, l := range kept {
			counts[strings.Count(l, string(d))]++
		}
		best, bestN := 0, 0
		for n, c := range counts {
			if c > bestN || (c == bestN && n > best) {
				best, bestN = n, c
			}
		}
		stats[d] = stat{best, float64(bestN) / float64(len(kept))}
	}
	for consistency := 1.0; consistency >= 0.9; consistency -= 0.01 {
		for _, d := range []rune{',', '\t', ';'} {
			if s := stats[d]; s.mode > 0 && s.freq >= consistency-1e-9 {
				return d
			}
		}
	}
	return ','
}

// readXLSX lit la première feuille d'un classeur, valeurs calculées en cache (comme
// openpyxl en data_only). ponytail: dates rendues en numéro de série, pas en date.
func readXLSX(path string) ([][]any, error) {
	z, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer z.Close()
	load := func(name string, v any) error {
		f, err := z.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		return xml.NewDecoder(f).Decode(v)
	}
	var wb struct {
		Sheets []struct {
			RID string `xml:"http://schemas.openxmlformats.org/officeDocument/2006/relationships id,attr"`
		} `xml:"sheets>sheet"`
	}
	var rels struct {
		Rel []struct {
			ID     string `xml:"Id,attr"`
			Target string `xml:"Target,attr"`
		} `xml:"Relationship"`
	}
	if err := load("xl/workbook.xml", &wb); err != nil {
		return nil, err
	}
	if err := load("xl/_rels/workbook.xml.rels", &rels); err != nil {
		return nil, err
	}
	if len(wb.Sheets) == 0 {
		return nil, io.ErrUnexpectedEOF
	}
	sheet := ""
	for _, r := range rels.Rel {
		if r.ID == wb.Sheets[0].RID {
			sheet = r.Target
		}
	}
	if strings.HasPrefix(sheet, "/") {
		sheet = sheet[1:]
	} else {
		sheet = "xl/" + sheet
	}
	type run struct {
		T string `xml:"t"`
	}
	type rich struct {
		T string `xml:"t"`
		R []run  `xml:"r"`
	}
	text := func(r rich) string {
		s := r.T
		for _, x := range r.R {
			s += x.T
		}
		return s
	}
	var sst struct {
		SI []rich `xml:"si"`
	}
	load("xl/sharedStrings.xml", &sst) // facultatif
	var ws struct {
		Rows []struct {
			R int `xml:"r,attr"`
			C []struct {
				Ref string  `xml:"r,attr"`
				T   string  `xml:"t,attr"`
				V   *string `xml:"v"`
				IS  *rich   `xml:"is"`
			} `xml:"c"`
		} `xml:"sheetData>row"`
	}
	if err := load(sheet, &ws); err != nil {
		return nil, err
	}
	var rows [][]any
	for ri, row := range ws.Rows {
		idx := row.R - 1
		if idx < 0 {
			idx = ri
		}
		for len(rows) <= idx {
			rows = append(rows, nil)
		}
		var cells []any
		for ci, c := range row.C {
			col := ci
			if letters := strings.TrimRight(c.Ref, "0123456789"); letters != "" {
				col = 0
				for _, ch := range strings.ToUpper(letters) {
					col = col*26 + int(ch-'A'+1)
				}
				col--
			}
			for len(cells) <= col {
				cells = append(cells, nil)
			}
			cells[col] = xlsxValue(c.T, c.V, c.IS, sst.SI, text)
		}
		rows[idx] = cells
	}
	return rows, nil
}

func xlsxValue[R any](t string, v *string, is *R, shared []R, text func(R) string) any {
	switch t {
	case "inlineStr":
		if is != nil {
			return text(*is)
		}
		return nil
	case "s":
		if v != nil {
			if i, err := strconv.Atoi(*v); err == nil && i >= 0 && i < len(shared) {
				return text(shared[i])
			}
		}
		return nil
	}
	if v == nil {
		return nil
	}
	switch t {
	case "b":
		if *v == "1" {
			return "True"
		}
		return "False"
	case "str", "e":
		return *v
	}
	if _, err := strconv.ParseInt(*v, 10, 64); err == nil {
		return *v
	}
	if f, err := strconv.ParseFloat(*v, 64); err == nil {
		return pyStr(f)
	}
	return *v
}

package tools

import (
	"archive/zip"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/webassembly"
	"github.com/xuri/excelize/v2"
)

// readDocument : texte d'un PDF, Excel ou Word, fenêtré par caractères et encadré
// comme contenu externe (OUT-18, `loom/tools/read.py:286-324`).
func readDocument(path, rel string, args map[string]any, maxChars int) (string, error) {
	var text string
	var err error
	switch strings.ToLower(filepath.Ext(path)) {
	case ".pdf":
		text, err = pdfText(path)
	case ".docx":
		text, err = docxText(path)
	default:
		text, err = xlsxText(path)
	}
	if err != nil {
		return "", Errorf("lecture impossible de %s : %v", rel, err)
	}
	if text = strings.TrimSpace(text); text == "" {
		return fmt.Sprintf("(document sans texte extractible : %s)", rel), nil
	}
	start := 1
	if v, ok := args["start_char"]; ok && v != nil && v != "" {
		n, ok := intArg(v)
		if !ok {
			return "", Errorf("start_char doit être un entier (1-based)")
		}
		start = n
	}
	total := utf8.RuneCountInString(text)
	if start < 1 {
		return "", Errorf("start_char doit être >= 1 (1-based)")
	}
	if start > total {
		return "", Errorf("start_char=%d hors document : %s a %d caractères", start, rel, total)
	}
	runes := []rune(text)
	end := min(total, start-1+maxChars)
	footer := fmt.Sprintf("\n[FIN DU DOCUMENT — caractères %d–%d sur %d.]", start, total, total)
	if end < total {
		footer = fmt.Sprintf("\n[affiché caractères %d–%d sur %d — le DOCUMENT continue. "+
			"Lis la suite avec read_file(path, start_char=%d).]", start, end, total, end+1)
	}
	return Untrusted(string(runes[start-1:end]), "document "+rel) + footer, nil
}

var (
	pdfOnce sync.Once
	pdfMu   sync.Mutex
	pdfInst pdfium.Pdfium
	pdfErr  error
)

// pdfText : texte des pages joint par une ligne vide. PDFium en WebAssembly, sans cgo.
// ponytail: une instance unique, chargée au premier PDF et gardée (la mémoire
// WebAssembly n'est jamais rendue) ; un pool si les lectures PDF parallèles comptent.
func pdfText(path string) (string, error) {
	pdfOnce.Do(func() {
		pool, err := webassembly.Init(webassembly.Config{MinIdle: 1, MaxIdle: 1, MaxTotal: 1})
		if err != nil {
			pdfErr = err
			return
		}
		pdfInst, pdfErr = pool.GetInstance(30 * time.Second)
	})
	if pdfErr != nil {
		return "", pdfErr
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	pdfMu.Lock()
	defer pdfMu.Unlock()
	doc, err := pdfInst.OpenDocument(&requests.OpenDocument{File: &data})
	if err != nil {
		return "", err
	}
	defer pdfInst.FPDF_CloseDocument(&requests.FPDF_CloseDocument{Document: doc.Document})
	count, err := pdfInst.FPDF_GetPageCount(&requests.FPDF_GetPageCount{Document: doc.Document})
	if err != nil {
		return "", err
	}
	pages := make([]string, count.PageCount)
	for i := range pages {
		res, err := pdfInst.GetPageText(&requests.GetPageText{Page: requests.Page{
			ByIndex: &requests.PageByIndex{Document: doc.Document, Index: i}}})
		if err != nil {
			return "", err
		}
		pages[i] = res.Text
	}
	return strings.Join(pages, "\n\n"), nil
}

// xlsxText : par feuille, `# Feuille : <nom>` puis les lignes non vides, cellules
// séparées par une tabulation et complétées jusqu'à la dernière colonne utilisée.
func xlsxText(path string) (string, error) {
	f, err := excelize.OpenFile(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var out []string
	for _, name := range f.GetSheetList() {
		rows, err := f.GetRows(name)
		if err != nil {
			continue // feuille de graphique : pas de cellules
		}
		out = append(out, "# Feuille : "+name)
		width := 0
		for _, row := range rows {
			width = max(width, len(row))
		}
		for _, row := range rows {
			if strings.Join(row, "") == "" {
				continue
			}
			out = append(out, strings.Join(append(row, make([]string, width-len(row))...), "\t"))
		}
	}
	return strings.Join(out, "\n"), nil
}

// docxText : un paragraphe du corps par ligne (tableaux exclus), texte des runs
// directs et des liens, comme python-docx.
func docxText(path string) (string, error) {
	z, err := zip.OpenReader(path)
	if err != nil {
		return "", err
	}
	defer z.Close()
	var doc io.ReadCloser
	for _, f := range z.File {
		if f.Name == "word/document.xml" {
			if doc, err = f.Open(); err != nil {
				return "", err
			}
			break
		}
	}
	if doc == nil {
		return "", errors.New("word/document.xml absent")
	}
	defer doc.Close()
	dec := xml.NewDecoder(doc)
	var stack []string
	var paras []string
	var cur strings.Builder
	pDepth := -1 // profondeur du paragraphe de corps en cours
	runOK := func() bool {
		d := len(stack) - 1 // stack[d] = "r"
		return pDepth >= 0 && (d == pDepth+1 || (d == pDepth+2 && stack[pDepth+1] == "hyperlink"))
	}
	inRun := func() bool { return len(stack) >= 1 && stack[len(stack)-1] == "r" && runOK() }
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := t.Name.Local
			if name == "p" && pDepth < 0 && len(stack) > 0 && stack[len(stack)-1] == "body" {
				pDepth = len(stack)
				cur.Reset()
			} else if inRun() {
				switch name {
				case "tab", "ptab":
					cur.WriteString("\t")
				case "cr":
					cur.WriteString("\n")
				case "noBreakHyphen":
					cur.WriteString("-")
				case "br":
					brk := "\n"
					for _, a := range t.Attr {
						if a.Name.Local == "type" && a.Value != "textWrapping" {
							brk = ""
						}
					}
					cur.WriteString(brk)
				}
			}
			stack = append(stack, name)
		case xml.CharData:
			if n := len(stack); n >= 2 && stack[n-1] == "t" && stack[n-2] == "r" {
				stack = stack[:n-1]
				if inRun() {
					cur.Write(t)
				}
				stack = append(stack, "t")
			}
		case xml.EndElement:
			stack = stack[:len(stack)-1]
			if len(stack) == pDepth && t.Name.Local == "p" {
				paras = append(paras, cur.String())
				pDepth = -1
			}
		}
	}
	return strings.Join(paras, "\n"), nil
}

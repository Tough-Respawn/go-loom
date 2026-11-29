package tools

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Valeurs attendues relevées sur `loom/tools/calc.py` (Python 3.13.13) le 2026-11-29.
var calcOracle = map[string]string{
	"(55000-600)*0.2":         "(55000-600)*0.2 = 10880",
	"2^10":                    "2^10 = 1024",
	"9^9^9":                   "erreur: exposant trop grand (calcul refusé pour éviter un gel) : |387420489| dépasse 10000",
	"1/3":                     "1/3 = 0.3333333333333333 (~ 0.3333)",
	"0.1+0.2":                 "0.1+0.2 = 0.30000000000000004 (~ 0.3000)",
	"2**100":                  "2**100 = 1267650600228229401496703205376",
	"-2**2":                   "-2**2 = -4",
	"2**-1":                   "2**-1 = 0.5",
	"7//2":                    "7//2 = 3",
	"-7//2":                   "-7//2 = -4",
	"-7%3":                    "-7%3 = 2",
	"7.5%2":                   "7.5%2 = 1.5",
	"10%":                     "10% = 0.1",
	"50%*200":                 "50%*200 = 100",
	"2pi":                     "2pi = 6.283185307179586 (~ 6.2832)",
	"3(4+1)":                  "3(4+1) = 15",
	"(1+2)(3+4)":              "(1+2)(3+4) = 21",
	"log10(1000)":             "log10(1000) = 3",
	"1e3*2":                   "1e3*2 = 2000",
	"1e-5":                    "1e-5 = 1e-05",
	"√16":                     "√16 = 4",
	"√(9+16)":                 "√(9+16) = 5",
	"2²":                      "2² = 4",
	"10⁻³":                    "10⁻³ = 0.001",
	"5×3÷2":                   "5×3÷2 = 7.5",
	"6−2":                     "6−2 = 4",
	"π":                       "π = 3.141592653589793 (~ 3.1416)",
	"tau":                     "tau = 6.283185307179586 (~ 6.2832)",
	"e":                       "e = 2.718281828459045 (~ 2.7183)",
	"inf":                     "inf = inf",
	"-inf":                    "-inf = -inf",
	"sqrt(-1)":                "erreur: calcul impossible : math domain error",
	"1/0":                     "erreur: division par zéro",
	"5//0":                    "erreur: division par zéro",
	"5%0":                     "erreur: division par zéro",
	"log(100, 10)":            "log(100, 10) = 2",
	"ln(e)":                   "ln(e) = 1",
	"log(8,2)":                "log(8,2) = 3",
	"factorial(20)":           "factorial(20) = 2432902008176640000",
	"comb(10,3)":              "comb(10,3) = 120",
	"perm(5)":                 "perm(5) = 120",
	"perm(5,2)":               "perm(5,2) = 20",
	"gcd(12,18)":              "gcd(12,18) = 6",
	"lcm(4,6)":                "lcm(4,6) = 12",
	"round(2.5)":              "round(2.5) = 2",
	"round(3.14159,2)":        "round(3.14159,2) = 3.14",
	"round(7,2)":              "round(7,2) = 7",
	"abs(-3)":                 "abs(-3) = 3",
	"min(3,1,2)":              "min(3,1,2) = 1",
	"max(1,2)":                "max(1,2) = 2",
	"pow(2,10)":               "pow(2,10) = 1024",
	"pow(2,0.5)":              "pow(2,0.5) = 1.4142135623730951 (~ 1.4142)",
	"sign(-4)":                "sign(-4) = -1",
	"floor(2.7)":              "floor(2.7) = 2",
	"ceil(2.1)":               "ceil(2.1) = 3",
	"trunc(-2.7)":             "trunc(-2.7) = -2",
	"hypot(3,4)":              "hypot(3,4) = 5",
	"degrees(pi)":             "degrees(pi) = 180",
	"cbrt(27)":                "cbrt(27) = 3",
	"fmod(7,3)":               "fmod(7,3) = 1",
	"copysign(1,-0.0)":        "copysign(1,-0.0) = -1",
	"1,5":                     "erreur: virgule inattendue : utilise un POINT décimal (1.5, pas 1,5) et pas de séparateur de milliers (1000, pas 1,000). La virgule ne sépare que les arguments d'une fonction, ex. log(100, 10).",
	"1,000":                   "erreur: virgule inattendue : utilise un POINT décimal (1.5, pas 1,5) et pas de séparateur de milliers (1000, pas 1,000). La virgule ne sépare que les arguments d'une fonction, ex. log(100, 10).",
	"foo":                     "erreur: nom inconnu : foo (constantes admises : pi, e, tau, inf)",
	"foo(2)":                  "erreur: fonction non autorisée : foo (admises : abs, acos, acosh, asin, asinh, atan, atan2, atanh, cbrt, ceil, comb, copysign, cos, cosh, degrees, exp, expm1, fabs, factorial, floor, fmod, gcd, hypot, lcm, ln, log, log10, log1p, log2, max, min, perm, pow, radians, round, sign, sin, sinh, sqrt, tan, tanh, trunc)",
	`"x"`:                     "erreur: chaîne 'x' : les références de colonnes exigent le paramètre `file` (sinon l'expression doit être purement numérique)",
	"2+":                      "erreur: expression invalide : invalid syntax",
	"10.0**400":               "erreur: calcul impossible : (34, 'Result too large')",
	"1e308*10":                "1e308*10 = inf",
	"123456789.123456789":     "123456789.123456789 = 123456789.12345679 (~ 123 456 789.1235)",
	"1/7*1000000":             "1/7*1000000 = 142857.14285714284 (~ 142 857.1429)",
	"100000000000000000000.0": "100000000000000000000.0 = 100000000000000000000",
	"exp(1000)":               "erreur: calcul impossible : math range error",
	"atan2(1,1)":              "atan2(1,1) = 0.7853981633974483 (~ 0.7854)",
	"abs(-0.0)":               "abs(-0.0) = 0",
	"12345678901234567890":    "12345678901234567890 = 12345678901234567890",
	"1_000+1":                 "erreur: nom inconnu : _000 (constantes admises : pi, e, tau, inf)",
	"0x10":                    "erreur: nom inconnu : x10 (constantes admises : pi, e, tau, inf)",
	// sin(pi) : Loom rend 1.2246467991473532e-16 (libm C), Go 1.2246467991473515e-16 ;
	// la trigonométrie de Go n'est pas arrondie correctement au dernier chiffre.
	"sin(pi/2)":   "sin(pi/2) = 1",
	"1e16":        "1e16 = 10000000000000000",
	"10**20/1":    "10**20/1 = 100000000000000000000",
	"2**1023*2.0": "2**1023*2.0 = inf",
	"1234567.891": "1234567.891 = 1234567.891",
	"2^-3":        "2^-3 = 0.125",
	"sqrt(4)(2)":  "sqrt(4)(2) = 4",
	"2e":          "2e = 5.43656365691809 (~ 5.4366)",
	"100%3":       "100%3 = 1",
	"2 % 3":       "2 % 3 = 2",
	"e2":          "erreur: nom inconnu : e2 (constantes admises : pi, e, tau, inf)",
	"10%(3)":      "10%(3) = 1",
	"√2√2":        "√2√2 = 2.0000000000000004 (~ 2.0000)",
	"log10 (100)": "log10 (100) = 2",
}

func TestCalculateMatchesLoom(t *testing.T) {
	r := NewRegistry(Calculate(t.TempDir()))
	for expr, want := range calcOracle {
		if got := r.Run("calculate", map[string]any{"expression": expr}); got != want {
			t.Errorf("%s:\n got %q\nwant %q", expr, got, want)
		}
	}
	if got := r.Run("calculate", map[string]any{"expression": strings.Repeat("1", 2001)}); got != "erreur: expression trop longue (2000 caractères max)" {
		t.Errorf("longueur : %q", got)
	}
}

// Les fonctions qui contournaient la garde d'exposant dans Loom (« À ne pas reproduire »)
// doivent répondre vite, par une erreur.
func TestCalculateNoFreeze(t *testing.T) {
	r := NewRegistry(Calculate(t.TempDir()))
	for _, expr := range []string{"pow(9, 10**9)", "factorial(10**9)", "comb(10**9, 5*10**8)", "perm(10**9)",
		"perm(10**9, 10**8)", "(10**1000)**10000", "9^9^9"} {
		start := time.Now()
		got := r.Run("calculate", map[string]any{"expression": expr})
		if !strings.HasPrefix(got, "erreur:") || time.Since(start) > time.Second {
			t.Errorf("%s : %q en %v", expr, got, time.Since(start))
		}
	}
	if got := r.Run("calculate", map[string]any{"expression": "comb(10**9, 2)"}); got != "comb(10**9, 2) = 499999999500000000" {
		t.Errorf("comb avec k petit : %q", got)
	}
}

func TestCalculateCSV(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "compta.csv"), "Compte;Débit\n512;1 234,50\n401;10\n512;€ 5\n")
	write(t, filepath.Join(dir, "v.csv"), "\ufeffnom,montant,note\na,10,x\nb,,\nc,2.5,y\n")
	r := NewRegistry(Calculate(dir))
	cases := []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"expression": `sum("Débit")`, "file": "compta.csv", "where": map[string]any{"column": "Compte", "equals": "512"}},
			`sum("Débit") = 1239.5  [compta.csv : 2 ligne(s) considérée(s)]`},
		{map[string]any{"expression": `sum("débit") - 4`, "file": "compta.csv"}, `sum("débit") - 4 = 1245.5  [compta.csv : 3 ligne(s) considérée(s)]`},
		{map[string]any{"expression": `avg("montant")`, "file": "v.csv"}, `avg("montant") = 6.25  [v.csv : 3 ligne(s) considérée(s)]`},
		{map[string]any{"expression": `count("note")`, "file": "v.csv"}, `count("note") = 2  [v.csv : 3 ligne(s) considérée(s)]`},
		{map[string]any{"expression": `min("note")`, "file": "v.csv"}, "erreur: colonne 'note' : aucune valeur numérique"},
		{map[string]any{"expression": `sum("note")`, "file": "v.csv"}, `sum("note") = 0  [v.csv : 3 ligne(s) considérée(s)]`},
		{map[string]any{"expression": `"montant" + 1`, "file": "v.csv"}, "erreur: la colonne 'montant' doit passer par un agrégat (avg, count, max, mean, min, sum) avant d'entrer dans un calcul"},
		{map[string]any{"expression": `sum("absente")`, "file": "v.csv"}, "erreur: colonne inconnue : 'absente' (colonnes du fichier : nom, montant, note)"},
		{map[string]any{"expression": `sqrt("montant")`, "file": "v.csv"}, "erreur: sqrt n'accepte pas une colonne (agrégats : avg, count, max, mean, min, sum)"},
		{map[string]any{"expression": `sum("montant")`, "file": "v.csv", "where": map[string]any{"col": "nom"}}, "erreur: `where` attend {\"column\": \"...\", \"equals\": \"...\"}"},
		{map[string]any{"expression": `sum("montant")`, "file": "v.json"}, "erreur: format non supporté : .json (CSV, TSV ou XLSX)"},
	}
	for _, c := range cases {
		if got := r.Run("calculate", c.args); got != c.want {
			t.Errorf("%v:\n got %q\nwant %q", c.args, got, c.want)
		}
	}
}

func TestCalculateXLSX(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "t.xlsx")
	f, _ := os.Create(path)
	z := zip.NewWriter(f)
	files := map[string]string{
		"xl/workbook.xml":            `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Feuil1" sheetId="1" r:id="rId1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="x" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/sharedStrings.xml":       `<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><si><t>Compte</t></si><si><r><t>Mon</t></r><r><t>tant</t></r></si></sst>`,
		"xl/worksheets/sheet1.xml": `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>` +
			`<row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="s"><v>1</v></c></row>` +
			`<row r="2"><c r="A2"><v>512</v></c><c r="B2"><f>1+1</f><v>2.5</v></c></row>` +
			`<row r="4"><c r="A4" t="inlineStr"><is><t>401</t></is></c><c r="B4"><v>10</v></c></row>` +
			`</sheetData></worksheet>`,
	}
	for name, body := range files {
		w, _ := z.Create(name)
		w.Write([]byte(body))
	}
	z.Close()
	f.Close()
	r := NewRegistry(Calculate(dir))
	got := r.Run("calculate", map[string]any{"expression": `sum("Montant")*2`, "file": "t.xlsx"})
	if got != `sum("Montant")*2 = 25  [t.xlsx : 2 ligne(s) considérée(s)]` {
		t.Fatalf("got %q", got)
	}
	got = r.Run("calculate", map[string]any{"expression": `max("Montant")`, "file": "t.xlsx", "where": map[string]any{"column": "compte", "equals": 512}})
	if got != `max("Montant") = 2.5  [t.xlsx : 1 ligne(s) considérée(s)]` {
		t.Fatalf("where numérique : %q", got)
	}
}

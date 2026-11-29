package tools

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Évaluateur strict de `calculate` (OUT-40) : nombres, opérateurs, parenthèses,
// constantes et fonctions listées ; rien d'autre n'est exécutable. Sémantique de
// Python (`loom/tools/calc.py`) : entiers exacts, division vraie, // et % planchers.

// ---- normalisation (`calc.py:132-202`) ----

var superscript = map[rune]rune{
	'⁰': '0', '¹': '1', '²': '2', '³': '3', '⁴': '4', '⁵': '5', '⁶': '6',
	'⁷': '7', '⁸': '8', '⁹': '9', '⁺': '+', '⁻': '-', '⁽': '(', '⁾': ')',
}

var unicodeOps = map[rune]string{
	'×': "*", '·': "*", '⋅': "*", '∗': "*", '∙': "*",
	'÷': "/", '∕': "/", '⁄': "/",
	0x2212: "-", 0x2011: "-", 0x2013: "-", 0x2014: "-", // moins et tirets Unicode
	'π': "pi", 'τ': "tau", '^': "**",
}

func normalizeExpr(expr string) string {
	var b strings.Builder
	rs := []rune(expr)
	var quote rune
	for i := 0; i < len(rs); {
		ch := rs[i]
		switch {
		case quote != 0:
			b.WriteRune(ch)
			if ch == quote {
				quote = 0
			}
			i++
		case ch == '\'' || ch == '"':
			quote = ch
			b.WriteRune(ch)
			i++
		case superscript[ch] != 0:
			b.WriteString("**(")
			for ; i < len(rs) && superscript[rs[i]] != 0; i++ {
				b.WriteRune(superscript[rs[i]])
			}
			b.WriteString(")")
		default:
			if s, ok := unicodeOps[ch]; ok {
				b.WriteString(s)
			} else {
				b.WriteRune(ch)
			}
			i++
		}
	}
	s := []rune(b.String())
	for _, pass := range []func([]rune) []rune{sqrtPass, percentPass, implicitNumPass, implicitParenPass} {
		s = pass(s)
	}
	return string(s)
}

// numEnd : fin du motif Python `\d*\.?\d+` commençant en i (retour arrière compris), -1 sinon.
func numEnd(s []rune, i int) int {
	j := i
	for j < len(s) && unicode.IsDigit(s[j]) {
		j++
	}
	if j+1 < len(s) && s[j] == '.' && unicode.IsDigit(s[j+1]) {
		k := j + 1
		for k < len(s) && unicode.IsDigit(s[k]) {
			k++
		}
		return k
	}
	if j > i {
		return j
	}
	return -1
}

func skipSpace(s []rune, i int) int {
	for i < len(s) && unicode.IsSpace(s[i]) {
		i++
	}
	return i
}

func asciiWord(r rune) bool {
	return r < 128 && (r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r))
}

// sqrtPass : `√(` -> `sqrt(`, `√N` -> `sqrt(N)`, `√` restant -> `sqrt`.
func sqrtPass(s []rune) []rune {
	var out []rune
	for i := 0; i < len(s); i++ {
		if s[i] != '√' {
			out = append(out, s[i])
			continue
		}
		k := skipSpace(s, i+1)
		if k < len(s) && s[k] == '(' {
			out, i = append(out, []rune("sqrt(")...), k
		} else if e := numEnd(s, k); e >= 0 {
			out, i = append(append(append(out, []rune("sqrt(")...), s[k:e]...), ')'), e-1
		} else {
			out = append(out, []rune("sqrt")...)
		}
	}
	return out
}

// percentPass : `N%` sans opérande à droite -> `(N*0.01)` ; sinon modulo.
func percentPass(s []rune) []rune {
	var out []rune
	for i := 0; i < len(s); {
		if e := numEnd(s, i); e >= 0 {
			if k := skipSpace(s, e); k < len(s) && s[k] == '%' {
				m := skipSpace(s, k+1)
				if !(m < len(s) && (unicode.IsDigit(s[m]) || s[m] == '.' || s[m] == '(')) {
					out = append(append(append(out, '('), s[i:e]...), []rune("*0.01)")...)
					i = k + 1
					continue
				}
			}
		}
		out = append(out, s[i])
		i++
	}
	return out
}

// implicitNumPass : `2pi`, `3(` -> `2*pi`, `3*(` sans casser `log10` ni `1e3`.
func implicitNumPass(s []rune) []rune {
	var out []rune
	for i := 0; i < len(s); {
		if i == 0 || !(asciiWord(s[i-1]) || s[i-1] == '.') {
			if e := numEnd(s, i); e >= 0 && !expAhead(s, e) {
				if k := skipSpace(s, e); k < len(s) && (s[k] < 128 && unicode.IsLetter(s[k]) || s[k] == '_' || s[k] == '(') {
					out = append(append(out, s[i:e]...), '*')
					i = k
					continue
				}
			}
		}
		out = append(out, s[i])
		i++
	}
	return out
}

func expAhead(s []rune, e int) bool {
	if e >= len(s) || (s[e] != 'e' && s[e] != 'E') {
		return false
	}
	e++
	if e < len(s) && (s[e] == '+' || s[e] == '-') {
		e++
	}
	return e < len(s) && unicode.IsDigit(s[e])
}

// implicitParenPass : `)(`, `)x` -> `)*(`, `)*x`.
func implicitParenPass(s []rune) []rune {
	var out []rune
	for i := 0; i < len(s); {
		if s[i] == ')' {
			if k := skipSpace(s, i+1); k < len(s) && (asciiWord(s[k]) || s[k] == '(') {
				out = append(out, ')', '*')
				i = k
				continue
			}
		}
		out = append(out, s[i])
		i++
	}
	return out
}

// ---- analyse ----

type token struct {
	kind string // num, str, name, op, eof
	text string
}

type exprNode struct {
	kind string // num, str, name, bin, unary, call, tuple, compare, attr
	text string // littéral, nom, opérateur
	kids []*exprNode
	kw   bool // appel avec arguments nommés
}

type syntaxErr struct{ msg string }

func (e *syntaxErr) Error() string { return e.msg }

func lex(s string) ([]token, error) {
	rs := []rune(s)
	var toks []token
	for i := 0; i < len(rs); {
		ch := rs[i]
		switch {
		case unicode.IsSpace(ch):
			i++
		case unicode.IsDigit(ch) || (ch == '.' && i+1 < len(rs) && unicode.IsDigit(rs[i+1])):
			j := i
			for j < len(rs) && unicode.IsDigit(rs[j]) {
				j++
			}
			if j < len(rs) && rs[j] == '.' {
				j++
				for j < len(rs) && unicode.IsDigit(rs[j]) {
					j++
				}
			}
			if expAhead(rs, j) {
				j += 2
				for j < len(rs) && unicode.IsDigit(rs[j]) {
					j++
				}
			}
			lit := string(rs[i:j])
			if len(lit) > 1 && lit[0] == '0' && strings.Trim(lit, "0") != "" && !strings.ContainsAny(lit, ".eE") {
				return nil, &syntaxErr{"leading zeros in decimal integer literals are not permitted; use an 0o prefix for octal integers"}
			}
			toks = append(toks, token{"num", lit})
			i = j
		case ch == '_' || unicode.IsLetter(ch):
			j := i
			for j < len(rs) && (rs[j] == '_' || unicode.IsLetter(rs[j]) || unicode.IsDigit(rs[j])) {
				j++
			}
			toks = append(toks, token{"name", string(rs[i:j])})
			i = j
		case ch == '\'' || ch == '"':
			var b strings.Builder
			j := i + 1
			for ; j < len(rs) && rs[j] != ch; j++ {
				if rs[j] == '\\' && j+1 < len(rs) {
					j++
					switch rs[j] {
					case 'n':
						b.WriteRune('\n')
					case 't':
						b.WriteRune('\t')
					default:
						b.WriteRune(rs[j])
					}
					continue
				}
				b.WriteRune(rs[j])
			}
			if j >= len(rs) {
				return nil, &syntaxErr{"unterminated string literal (detected at line 1)"}
			}
			toks = append(toks, token{"str", b.String()})
			i = j + 1
		default:
			op := string(ch)
			if i+1 < len(rs) {
				switch two := string(rs[i : i+2]); two {
				case "**", "//", "<=", ">=", "==", "!=":
					op = two
				}
			}
			if !strings.Contains("+-*/%(),<>=.", string(ch)) && len(op) == 1 {
				return nil, &syntaxErr{"invalid syntax"}
			}
			toks = append(toks, token{"op", op})
			i += len([]rune(op))
		}
	}
	return append(toks, token{"eof", ""}), nil
}

type parser struct {
	toks []token
	pos  int
}

func (p *parser) peek() token { return p.toks[p.pos] }
func (p *parser) next() token { t := p.toks[p.pos]; p.pos++; return t }
func (p *parser) isOp(ops ...string) bool {
	t := p.peek()
	if t.kind != "op" {
		return false
	}
	for _, o := range ops {
		if t.text == o {
			return true
		}
	}
	return false
}

var errSyntax = &syntaxErr{"invalid syntax"}

func parseExpr(s string) (*exprNode, error) {
	toks, err := lex(s)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks}
	n, err := p.tuple()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != "eof" {
		return nil, errSyntax
	}
	return n, nil
}

// tuple : expr (',' expr)* [','] ; une virgule fait un tuple, refusé à l'évaluation.
func (p *parser) tuple() (*exprNode, error) {
	first, err := p.compare()
	if err != nil {
		return nil, err
	}
	if !p.isOp(",") {
		return first, nil
	}
	n := &exprNode{kind: "tuple", kids: []*exprNode{first}}
	for p.isOp(",") {
		p.next()
		if p.peek().kind == "eof" || p.isOp(")") {
			break
		}
		k, err := p.compare()
		if err != nil {
			return nil, err
		}
		n.kids = append(n.kids, k)
	}
	return n, nil
}

func (p *parser) compare() (*exprNode, error) {
	left, err := p.arith()
	if err != nil {
		return nil, err
	}
	if !p.isOp("<", ">", "<=", ">=", "==", "!=") {
		return left, nil
	}
	n := &exprNode{kind: "compare", kids: []*exprNode{left}}
	for p.isOp("<", ">", "<=", ">=", "==", "!=") {
		p.next()
		k, err := p.arith()
		if err != nil {
			return nil, err
		}
		n.kids = append(n.kids, k)
	}
	return n, nil
}

func (p *parser) arith() (*exprNode, error) {
	left, err := p.term()
	for err == nil && p.isOp("+", "-") {
		op := p.next().text
		var right *exprNode
		if right, err = p.term(); err == nil {
			left = &exprNode{kind: "bin", text: op, kids: []*exprNode{left, right}}
		}
	}
	return left, err
}

func (p *parser) term() (*exprNode, error) {
	left, err := p.factor()
	for err == nil && p.isOp("*", "/", "//", "%") {
		op := p.next().text
		var right *exprNode
		if right, err = p.factor(); err == nil {
			left = &exprNode{kind: "bin", text: op, kids: []*exprNode{left, right}}
		}
	}
	return left, err
}

func (p *parser) factor() (*exprNode, error) {
	if p.isOp("+", "-") {
		op := p.next().text
		k, err := p.factor()
		if err != nil {
			return nil, err
		}
		return &exprNode{kind: "unary", text: op, kids: []*exprNode{k}}, nil
	}
	return p.power()
}

// power : primary ['**' factor] ; `-2**2` = -(2**2), `2**-1` admis, associatif à droite.
func (p *parser) power() (*exprNode, error) {
	base, err := p.primary()
	if err != nil || !p.isOp("**") {
		return base, err
	}
	p.next()
	exp, err := p.factor()
	if err != nil {
		return nil, err
	}
	return &exprNode{kind: "bin", text: "**", kids: []*exprNode{base, exp}}, nil
}

func (p *parser) primary() (*exprNode, error) {
	n, err := p.atom()
	for err == nil {
		switch {
		case p.isOp("("):
			p.next()
			call := &exprNode{kind: "call", kids: []*exprNode{n}}
			for !p.isOp(")") {
				if p.peek().kind == "name" && p.toks[p.pos+1].kind == "op" && p.toks[p.pos+1].text == "=" {
					p.pos += 2
					call.kw = true
				}
				a, err := p.compare()
				if err != nil {
					return nil, err
				}
				call.kids = append(call.kids, a)
				if !p.isOp(",") {
					break
				}
				p.next()
			}
			if !p.isOp(")") {
				return nil, errSyntax
			}
			p.next()
			n = call
		case p.isOp(".") && p.toks[p.pos+1].kind == "name":
			p.pos += 2
			n = &exprNode{kind: "attr", kids: []*exprNode{n}}
		default:
			return n, nil
		}
	}
	return nil, err
}

func (p *parser) atom() (*exprNode, error) {
	t := p.next()
	switch t.kind {
	case "num", "str", "name":
		return &exprNode{kind: t.kind, text: t.text}, nil
	}
	if t.kind == "op" && t.text == "(" {
		if p.isOp(")") {
			p.next()
			return &exprNode{kind: "tuple"}, nil
		}
		n, err := p.tuple()
		if err != nil {
			return nil, err
		}
		if !p.isOp(")") {
			return nil, errSyntax
		}
		p.next()
		return n, nil
	}
	return nil, errSyntax
}

// ---- évaluation ----

// Valeurs : *big.Int (entier exact), float64, *column (mode fichier).

type column struct {
	name   string
	values []any // string ou nil
}

type calcErr struct{ msg string } // OverflowError, ValueError de Python

func (e *calcErr) Error() string { return e.msg }

var errZeroDiv = errors.New("division par zéro")

// Gardes contre le gel (`calc.py:264-273`, et « À ne pas reproduire » : pow, factorial,
// comb, perm la contournaient).
const (
	maxExponent = 10000
	maxIntBits  = 1 << 22 // résultat entier d'une puissance (~1,26 million de chiffres)
	maxDigits   = 4300    // limite de conversion entier -> texte de Python 3.13
)

func tooBig(n any) error {
	return Errorf("argument trop grand (calcul refusé pour éviter un gel) : |%s| dépasse %d", pyStr(n), maxExponent)
}

type calc struct {
	headers []string
	rows    [][]any
	file    bool
}

func (c *calc) eval(n *exprNode) (any, error) {
	switch n.kind {
	case "num":
		if strings.ContainsAny(n.text, ".eE") {
			f, err := strconv.ParseFloat(n.text, 64)
			if err != nil && !math.IsInf(f, 0) {
				return nil, &syntaxErr{"invalid syntax"}
			}
			return f, nil
		}
		v, _ := new(big.Int).SetString(n.text, 10)
		return v, nil
	case "str":
		if !c.file {
			return nil, Errorf("chaîne %s : les références de colonnes exigent le "+
				"paramètre `file` (sinon l'expression doit être purement numérique)", pyStrRepr(n.text))
		}
		return c.column(n.text)
	case "name":
		switch n.text {
		case "pi":
			return math.Pi, nil
		case "e":
			return math.E, nil
		case "tau":
			return 2 * math.Pi, nil
		case "inf":
			return math.Inf(1), nil
		}
		return nil, Errorf("nom inconnu : %s (constantes admises : pi, e, tau, inf)", n.text)
	case "bin":
		a, err := c.eval(n.kids[0])
		if err != nil {
			return nil, err
		}
		b, err := c.eval(n.kids[1])
		if err != nil {
			return nil, err
		}
		if err := rejectCol(a); err != nil {
			return nil, err
		}
		if err := rejectCol(b); err != nil {
			return nil, err
		}
		return binOp(n.text, a, b)
	case "unary":
		v, err := c.eval(n.kids[0])
		if err != nil {
			return nil, err
		}
		if err := rejectCol(v); err != nil {
			return nil, err
		}
		if n.text == "+" {
			return v, nil
		}
		if i, ok := v.(*big.Int); ok {
			return new(big.Int).Neg(i), nil
		}
		return -v.(float64), nil
	case "call":
		return c.call(n)
	case "tuple":
		return nil, Errorf("virgule inattendue : utilise un POINT décimal (1.5, pas 1,5) et pas de " +
			"séparateur de milliers (1000, pas 1,000). La virgule ne sépare que les " +
			"arguments d'une fonction, ex. log(100, 10).")
	case "compare":
		return nil, Errorf("syntaxe non supportée : Compare")
	}
	return nil, Errorf("syntaxe non supportée : Attribute")
}

func rejectCol(v any) error {
	if col, ok := v.(*column); ok {
		return Errorf("la colonne %s doit passer par un agrégat (%s) avant d'entrer dans un calcul",
			pyStrRepr(col.name), aggList)
	}
	return nil
}

const aggList = "avg, count, max, mean, min, sum"

func (c *calc) call(n *exprNode) (any, error) {
	fn := n.kids[0]
	if fn.kind != "name" || n.kw {
		return nil, Errorf("appel non supporté")
	}
	args := make([]any, len(n.kids)-1)
	for i, k := range n.kids[1:] {
		v, err := c.eval(k)
		if err != nil {
			return nil, err
		}
		args[i] = v
	}
	if len(args) == 1 {
		if col, ok := args[0].(*column); ok {
			return aggregate(fn.text, col)
		}
	}
	for _, a := range args {
		if err := rejectCol(a); err != nil {
			return nil, err
		}
	}
	f, ok := calcFuncs[fn.text]
	if !ok {
		return nil, Errorf("fonction non autorisée : %s (admises : %s)", fn.text, strings.Join(funcNames(), ", "))
	}
	return f(args)
}

func funcNames() []string {
	names := make([]string, 0, len(calcFuncs))
	for k := range calcFuncs {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// toFloat convertit comme float() de Python.
func toFloat(v any) (float64, error) {
	switch t := v.(type) {
	case float64:
		return t, nil
	case *big.Int:
		f, _ := new(big.Float).SetInt(t).Float64()
		if math.IsInf(f, 0) {
			return 0, &calcErr{"int too large to convert to float"}
		}
		return f, nil
	}
	return 0, fmt.Errorf("type non numérique : %T", v)
}

func binOp(op string, a, b any) (any, error) {
	if op == "**" {
		return powOp(a, b)
	}
	ai, aInt := a.(*big.Int)
	bi, bInt := b.(*big.Int)
	if aInt && bInt {
		switch op {
		case "+":
			return new(big.Int).Add(ai, bi), nil
		case "-":
			return new(big.Int).Sub(ai, bi), nil
		case "*":
			return new(big.Int).Mul(ai, bi), nil
		}
		if bi.Sign() == 0 {
			return nil, errZeroDiv
		}
		if op == "/" {
			f, _ := new(big.Rat).SetFrac(ai, bi).Float64()
			if math.IsInf(f, 0) {
				return nil, &calcErr{"integer division result too large for a float"}
			}
			return f, nil
		}
		q, r := new(big.Int).QuoRem(ai, bi, new(big.Int))
		if r.Sign() != 0 && (r.Sign() < 0) != (bi.Sign() < 0) {
			q.Sub(q, big.NewInt(1))
			r.Add(r, bi)
		}
		if op == "//" {
			return q, nil
		}
		return r, nil
	}
	x, err := toFloat(a)
	if err != nil {
		return nil, err
	}
	y, err := toFloat(b)
	if err != nil {
		return nil, err
	}
	switch op {
	case "+":
		return x + y, nil
	case "-":
		return x - y, nil
	case "*":
		return x * y, nil
	}
	if y == 0 {
		return nil, errZeroDiv
	}
	if op == "/" {
		return x / y, nil
	}
	div, mod := pyDivmod(x, y)
	if op == "//" {
		return div, nil
	}
	return mod, nil
}

// pyDivmod reproduit float_divmod de CPython.
func pyDivmod(vx, wx float64) (float64, float64) {
	mod := math.Mod(vx, wx)
	div := (vx - mod) / wx
	if mod != 0 {
		if (wx < 0) != (mod < 0) {
			mod += wx
			div -= 1
		}
	} else {
		mod = math.Copysign(0, wx)
	}
	if div != 0 {
		fd := math.Floor(div)
		if div-fd > 0.5 {
			fd++
		}
		div = fd
	} else {
		div = math.Copysign(0, vx/wx)
	}
	return div, mod
}

func absGreater(v any, limit int64) bool {
	switch t := v.(type) {
	case *big.Int:
		return new(big.Int).Abs(t).Cmp(big.NewInt(limit)) > 0
	case float64:
		return math.Abs(t) > float64(limit)
	}
	return false
}

// powOp : puissance bornée (`_safe_pow`, `calc.py:264-273`).
func powOp(a, b any) (any, error) {
	if absGreater(b, maxExponent) && absGreater(a, 1) {
		return nil, Errorf("exposant trop grand (calcul refusé pour éviter un gel) : |%s| dépasse %d", pyStr(b), maxExponent)
	}
	ai, aInt := a.(*big.Int)
	bi, bInt := b.(*big.Int)
	if aInt && bInt && bi.Sign() >= 0 {
		if bits := int64(ai.BitLen()) * bi.Int64(); ai.CmpAbs(big.NewInt(1)) > 0 && bits > maxIntBits {
			return nil, Errorf("résultat trop grand (calcul refusé pour éviter un gel) : environ %d chiffres", int64(float64(bits)*math.Log10(2)))
		}
		return new(big.Int).Exp(ai, bi, nil), nil
	}
	x, err := toFloat(a)
	if err != nil {
		return nil, err
	}
	y, err := toFloat(b)
	if err != nil {
		return nil, err
	}
	if x == 0 && y < 0 {
		return nil, errZeroDiv
	}
	if x < 0 && y != math.Trunc(y) && !math.IsInf(y, 0) && !math.IsNaN(y) {
		// ponytail: Python rend un complexe ; refusé ici, aucun calcul métier n'en a besoin.
		return nil, &calcErr{"résultat complexe (base négative, exposant non entier)"}
	}
	r := accuratePow(x, y)
	if math.IsInf(r, 0) && !math.IsInf(x, 0) && !math.IsInf(y, 0) {
		return nil, &calcErr{"(34, 'Result too large')"}
	}
	return r, nil
}

// accuratePow : x**y avec la partie entière de l'exposant multipliée exactement sur
// 256 bits et un seul arrondi final ; math.Pow cumule une erreur par multiplication
// (ln(3)**100 : 100 unités du dernier chiffre d'écart avec Loom).
// ponytail: la partie fractionnaire reste math.Pow (écart possible d'une unité).
func accuratePow(x, y float64) float64 {
	yi, yf := math.Modf(math.Abs(y))
	if x == 0 || x == 1 || y == 0 || math.IsInf(x, 0) || math.IsNaN(x) || math.IsInf(y, 0) || math.IsNaN(y) || yi > 1<<31 {
		return math.Pow(x, y)
	}
	acc := new(big.Float).SetPrec(256).SetInt64(1)
	base := new(big.Float).SetPrec(256).SetFloat64(math.Abs(x))
	for n := int64(yi); n > 0; n >>= 1 {
		if n&1 == 1 {
			acc.Mul(acc, base)
		}
		base.Mul(base, base)
	}
	if yf != 0 {
		acc.Mul(acc, new(big.Float).SetPrec(256).SetFloat64(math.Pow(math.Abs(x), yf)))
	}
	if y < 0 {
		acc.Quo(new(big.Float).SetPrec(256).SetInt64(1), acc)
	}
	r, _ := acc.Float64()
	if x < 0 && math.Mod(yi, 2) == 1 {
		r = -r
	}
	return r
}

// ---- formatage ----

// pyStr rend str() de Python pour un nombre.
func pyStr(v any) string {
	switch t := v.(type) {
	case *big.Int:
		return t.String()
	case float64:
		switch {
		case math.IsNaN(t):
			return "nan"
		case math.IsInf(t, 1):
			return "inf"
		case math.IsInf(t, -1):
			return "-inf"
		}
		return pyFloat(t)
	}
	return fmt.Sprint(v)
}

func pyStrRepr(s string) string {
	q := "'"
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = `"`
	}
	r := strings.NewReplacer(`\`, `\\`, q, `\`+q, "\n", `\n`, "\r", `\r`, "\t", `\t`)
	return q + r.Replace(s) + q
}

func intText(i *big.Int) (string, error) {
	if i.BitLen() > 15000 {
		return "", Errorf("calcul impossible : résultat de plus de %d chiffres", maxDigits)
	}
	s := i.String()
	if len(strings.TrimPrefix(s, "-")) > maxDigits {
		return "", Errorf("calcul impossible : résultat de plus de %d chiffres", maxDigits)
	}
	return s, nil
}

// fmtCalc : résultat exact d'abord, arrondi lisible en plus quand le flottant est
// verbeux (`calc.py:366-373`).
func fmtCalc(v any) (string, error) {
	if i, ok := v.(*big.Int); ok {
		return intText(i)
	}
	f := v.(float64)
	if !math.IsInf(f, 0) && f == math.Trunc(f) {
		i, _ := new(big.Float).SetFloat64(f).Int(nil)
		return i.String(), nil
	}
	text := pyStr(f)
	if len(text) > 12 {
		text += " (~ " + groupThousands(strconv.FormatFloat(f, 'f', 4, 64)) + ")"
	}
	return text, nil
}

func groupThousands(s string) string {
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	intPart, frac, _ := strings.Cut(s, ".")
	var b strings.Builder
	for i, d := range intPart {
		if i > 0 && (len(intPart)-i)%3 == 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(d)
	}
	return sign + b.String() + "." + frac
}

// calculate évalue expression, en mode fichier si file est donné (OUT-40, OUT-41).
func calculate(workspace string, args map[string]any) (string, error) {
	expression := strArg(args, "expression")
	if expression == "" {
		return "", Errorf("argument 'expression' manquant")
	}
	if len([]rune(expression)) > 2000 {
		return "", Errorf("expression trop longue (2000 caractères max)")
	}
	c := &calc{}
	info := ""
	if file, _ := args["file"].(string); file != "" {
		path, err := resolvePath(workspace, file)
		if err != nil {
			return "", err
		}
		if c.headers, c.rows, err = loadTable(path); err != nil {
			return "", err
		}
		if w := args["where"]; w != nil && w != "" {
			if c.rows, err = applyWhere(c.headers, c.rows, w); err != nil {
				return "", err
			}
		}
		c.file = true
		info = fmt.Sprintf("  [%s : %d ligne(s) considérée(s)]", filepath.Base(strings.ReplaceAll(file, `\`, "/")), len(c.rows))
	}
	tree, err := parseExpr(normalizeExpr(expression))
	if err != nil {
		return "", Errorf("expression invalide : %s", err)
	}
	res, err := c.eval(tree)
	var ce *calcErr
	var se *syntaxErr
	switch {
	case errors.Is(err, errZeroDiv):
		return "", Errorf("division par zéro")
	case errors.As(err, &ce):
		return "", Errorf("calcul impossible : %s", ce.msg)
	case errors.As(err, &se):
		return "", Errorf("expression invalide : %s", se.msg)
	case err != nil:
		return "", err
	}
	if err := rejectCol(res); err != nil {
		return "", err
	}
	text, err := fmtCalc(res)
	if err != nil {
		return "", err
	}
	return expression + " = " + text + info, nil
}

// Calculate rend l'outil calculate (OUT-40, OUT-41).
func Calculate(workspace string) Spec {
	return Spec{
		Name: "calculate",
		Description: "Evaluates arithmetic EXACTLY. ALWAYS use it for any calculation beyond a " +
			"single trivial operation — money, percentages, VAT, totals — and NEVER " +
			"compute multi-step arithmetic in your head: language models routinely " +
			"get sums wrong. Plain expressions: (55000-600)*0.2, 2^10, sqrt/log/trig " +
			"and usual math functions accepted. With `file` (CSV/TSV/XLSX), quoted " +
			`strings become COLUMN references with aggregates — sum("Debit") - ` +
			`sum("Credit"), avg, count — and ` + "`where`" + ` filters rows first: NEVER sum ` +
			"table rows mentally.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"expression": map[string]any{
					"type": "string",
					"description": "Arithmetic expression, e.g. (55000-600)*0.2 — or with file: " +
						`sum("Debit") - sum("Credit")`,
				},
				"file": map[string]any{
					"type": "string",
					"description": "Optional CSV/TSV/XLSX path (workspace-relative). Enables " +
						"column references and aggregates.",
				},
				"where": map[string]any{
					"type":        "object",
					"description": `Optional row filter before aggregating: {"column": "Compte", "equals": "512"}`,
					"properties": map[string]any{
						"column": map[string]any{"type": "string"},
						"equals": map[string]any{},
					},
				},
			},
			"required": []any{"expression"},
		},
		Run: func(args map[string]any) (string, error) { return calculate(workspace, args) },
	}
}

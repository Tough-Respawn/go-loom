package tools

import (
	"fmt"
	"math"
	"math/big"
)

// Fonctions admises par calculate (`calc.py:206-249`), sémantique de Python. Une
// erreur de type (TypeError) remonte telle quelle (« erreur inattendue »), comme Loom.
// ponytail: log, exp, trigonométrie et puissances fractionnaires passent par le paquet
// math de Go, qui peut différer de la libm C de Loom d'une unité sur le dernier chiffre
// (67 cas sur 1500 expressions tirées au hasard le 2026-11-29). Arithmétique, entiers,
// puissances entières et hypot : identiques.

type calcFunc func(args []any) (any, error)

var calcFuncs map[string]calcFunc

func init() {
	calcFuncs = map[string]calcFunc{
		"abs":       fAbs,
		"fabs":      floatFn("fabs", math.Abs),
		"round":     fRound,
		"min":       fMinMax("min", -1),
		"max":       fMinMax("max", 1),
		"pow":       fPow,
		"sign":      fSign,
		"copysign":  floatFn2(math.Copysign),
		"fmod":      fFmod,
		"sqrt":      floatFn("sqrt", math.Sqrt),
		"cbrt":      floatFn("cbrt", math.Cbrt),
		"floor":     toIntFn(math.Floor),
		"ceil":      toIntFn(math.Ceil),
		"trunc":     toIntFn(math.Trunc),
		"log":       fLog,
		"ln":        fLog,
		"log10":     logFn(math.Log10, math.Log10(2)),
		"log2":      logFn(math.Log2, 1),
		"log1p":     floatFn("log1p", math.Log1p),
		"exp":       floatFn("exp", math.Exp),
		"expm1":     floatFn("expm1", math.Expm1),
		"factorial": fFactorial,
		"gcd":       fGcdLcm(false),
		"lcm":       fGcdLcm(true),
		"comb":      fComb,
		"perm":      fPerm,
		"hypot":     fHypot,
		"sin":       floatFn("sin", math.Sin),
		"cos":       floatFn("cos", math.Cos),
		"tan":       floatFn("tan", math.Tan),
		"asin":      floatFn("asin", math.Asin),
		"acos":      floatFn("acos", math.Acos),
		"atan":      floatFn("atan", math.Atan),
		"atan2":     floatFn2(math.Atan2),
		"sinh":      floatFn("sinh", math.Sinh),
		"cosh":      floatFn("cosh", math.Cosh),
		"tanh":      floatFn("tanh", math.Tanh),
		"asinh":     floatFn("asinh", math.Asinh),
		"acosh":     floatFn("acosh", math.Acosh),
		"atanh":     floatFn("atanh", math.Atanh),
		"degrees":   floatFn2Free(func(x float64) float64 { return x * (180.0 / math.Pi) }),
		"radians":   floatFn2Free(func(x float64) float64 { return x * (math.Pi / 180.0) }),
	}
}

func arity(name string, args []any, lo, hi int) error {
	if len(args) < lo || len(args) > hi {
		return fmt.Errorf("%s() : %d argument(s) reçu(s)", name, len(args))
	}
	return nil
}

func asInt(v any) (*big.Int, error) {
	if i, ok := v.(*big.Int); ok {
		return i, nil
	}
	return nil, fmt.Errorf("'float' object cannot be interpreted as an integer")
}

var (
	domainErr = &calcErr{"math domain error"}
	rangeErr  = &calcErr{"math range error"}
)

// logLike : une borne infinie depuis une entrée finie est une erreur de domaine.
var logLike = map[string]bool{"log1p": true, "atanh": true}

// floatFn : fonction math d'une variable, erreurs de domaine et de dépassement de C.
func floatFn(name string, f func(float64) float64) calcFunc {
	return func(args []any) (any, error) {
		if err := arity(name, args, 1, 1); err != nil {
			return nil, err
		}
		x, err := toFloat(args[0])
		if err != nil {
			return nil, err
		}
		r := f(x)
		if math.IsNaN(r) && !math.IsNaN(x) {
			return nil, domainErr
		}
		if math.IsInf(r, 0) && !math.IsInf(x, 0) {
			if logLike[name] {
				return nil, domainErr
			}
			return nil, rangeErr
		}
		return r, nil
	}
}

func floatFn2Free(f func(float64) float64) calcFunc {
	return func(args []any) (any, error) {
		if err := arity("", args, 1, 1); err != nil {
			return nil, err
		}
		x, err := toFloat(args[0])
		if err != nil {
			return nil, err
		}
		return f(x), nil
	}
}

func floatFn2(f func(a, b float64) float64) calcFunc {
	return func(args []any) (any, error) {
		if err := arity("", args, 2, 2); err != nil {
			return nil, err
		}
		x, err := toFloat(args[0])
		if err != nil {
			return nil, err
		}
		y, err := toFloat(args[1])
		if err != nil {
			return nil, err
		}
		return f(x, y), nil
	}
}

func fFmod(args []any) (any, error) {
	r, err := floatFn2(math.Mod)(args)
	if err != nil {
		return nil, err
	}
	if math.IsNaN(r.(float64)) {
		x, _ := toFloat(args[0])
		y, _ := toFloat(args[1])
		if !math.IsNaN(x) && !math.IsNaN(y) {
			return nil, domainErr
		}
	}
	return r, nil
}

// logOf : logarithme d'un nombre, entiers trop grands pour un flottant compris
// (comme loghelper de CPython : f(m) + e*f(2)).
func logOf(v any, f func(float64) float64, f2 float64) (float64, error) {
	if i, ok := v.(*big.Int); ok {
		if i.Sign() <= 0 {
			return 0, domainErr
		}
		if x, err := toFloat(i); err != nil {
			m := new(big.Float)
			e := new(big.Float).SetInt(i).MantExp(m)
			mf, _ := m.Float64()
			return f(mf) + float64(e)*f2, nil
		} else {
			return f(x), nil
		}
	}
	x := v.(float64)
	r := f(x)
	if math.IsNaN(r) && !math.IsNaN(x) || math.IsInf(r, 0) && !math.IsInf(x, 0) {
		return 0, domainErr
	}
	return r, nil
}

func logFn(f func(float64) float64, f2 float64) calcFunc {
	return func(args []any) (any, error) {
		if err := arity("log", args, 1, 1); err != nil {
			return nil, err
		}
		return logOf(args[0], f, f2)
	}
}

func fLog(args []any) (any, error) {
	if err := arity("log", args, 1, 2); err != nil {
		return nil, err
	}
	num, err := logOf(args[0], math.Log, math.Ln2)
	if err != nil || len(args) == 1 {
		return num, err
	}
	den, err := logOf(args[1], math.Log, math.Ln2)
	if err != nil {
		return nil, err
	}
	if den == 0 {
		return nil, errZeroDiv
	}
	return num / den, nil
}

func fAbs(args []any) (any, error) {
	if err := arity("abs", args, 1, 1); err != nil {
		return nil, err
	}
	if i, ok := args[0].(*big.Int); ok {
		return new(big.Int).Abs(i), nil
	}
	return math.Abs(args[0].(float64)), nil
}

func bigFromFloat(f float64) (*big.Int, error) {
	if math.IsNaN(f) {
		return nil, &calcErr{"cannot convert float NaN to integer"}
	}
	if math.IsInf(f, 0) {
		return nil, &calcErr{"cannot convert float infinity to integer"}
	}
	i, _ := new(big.Float).SetFloat64(f).Int(nil)
	return i, nil
}

func toIntFn(f func(float64) float64) calcFunc {
	return func(args []any) (any, error) {
		if err := arity("", args, 1, 1); err != nil {
			return nil, err
		}
		if i, ok := args[0].(*big.Int); ok {
			return i, nil
		}
		return bigFromFloat(f(args[0].(float64)))
	}
}

// roundHalfEven arrondit un rationnel exact à l'entier, au pair en cas d'égalité.
func roundHalfEven(r *big.Rat) *big.Int {
	q, m := new(big.Int).DivMod(r.Num(), r.Denom(), new(big.Int)) // q = plancher
	twice := new(big.Int).Lsh(m, 1)
	if c := twice.Cmp(r.Denom()); c > 0 || (c == 0 && q.Bit(0) == 1) {
		q.Add(q, big.NewInt(1))
	}
	return q
}

func fRound(args []any) (any, error) {
	if err := arity("round", args, 1, 2); err != nil {
		return nil, err
	}
	if len(args) == 1 {
		if i, ok := args[0].(*big.Int); ok {
			return i, nil
		}
		return bigFromFloat(math.RoundToEven(args[0].(float64)))
	}
	nd, err := asInt(args[1])
	if err != nil {
		return nil, err
	}
	if i, ok := args[0].(*big.Int); ok {
		if nd.Sign() >= 0 {
			return i, nil
		}
		k := new(big.Int).Neg(nd)
		if k.Cmp(big.NewInt(int64(len(i.String())+1))) > 0 {
			return big.NewInt(0), nil
		}
		p := new(big.Int).Exp(big.NewInt(10), k, nil)
		return new(big.Int).Mul(roundHalfEven(new(big.Rat).SetFrac(i, p)), p), nil
	}
	x := args[0].(float64)
	n := nd.Int64()
	if math.IsNaN(x) || math.IsInf(x, 0) || x == 0 || !nd.IsInt64() || n > 323 {
		return x, nil
	}
	if n < -308 {
		return math.Copysign(0, x), nil
	}
	p := new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(abs64(n)), nil))
	r := new(big.Rat).SetFloat64(x)
	if n >= 0 {
		r.Mul(r, p)
	} else {
		r.Quo(r, p)
	}
	z := new(big.Rat).SetInt(roundHalfEven(r))
	if n >= 0 {
		z.Quo(z, p)
	} else {
		z.Mul(z, p)
	}
	f, _ := z.Float64()
	if math.IsInf(f, 0) {
		return nil, &calcErr{"rounded value too large to represent"}
	}
	if f == 0 {
		f = math.Copysign(0, x)
	}
	return f, nil
}

func abs64(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}

// cmpNum compare exactement entiers et flottants ; ok=false si NaN.
func cmpNum(a, b any) (int, bool) {
	ai, aInt := a.(*big.Int)
	bi, bInt := b.(*big.Int)
	if aInt && bInt {
		return ai.Cmp(bi), true
	}
	toBF := func(v any) (*big.Float, bool) {
		if i, ok := v.(*big.Int); ok {
			return new(big.Float).SetInt(i), true
		}
		f := v.(float64)
		if math.IsNaN(f) {
			return nil, false
		}
		return new(big.Float).SetFloat64(f), true
	}
	x, ok1 := toBF(a)
	y, ok2 := toBF(b)
	if !ok1 || !ok2 {
		return 0, false
	}
	return x.Cmp(y), true
}

func fMinMax(name string, want int) calcFunc {
	return func(args []any) (any, error) {
		switch len(args) {
		case 0:
			return nil, fmt.Errorf("%s expected at least 1 argument, got 0", name)
		case 1:
			kind := "float"
			if _, ok := args[0].(*big.Int); ok {
				kind = "int"
			}
			return nil, fmt.Errorf("'%s' object is not iterable", kind)
		}
		best := args[0]
		for _, a := range args[1:] {
			if c, ok := cmpNum(a, best); ok && c == want {
				best = a
			}
		}
		return best, nil
	}
}

func fPow(args []any) (any, error) {
	if err := arity("pow", args, 2, 3); err != nil {
		return nil, err
	}
	if len(args) == 2 {
		return powOp(args[0], args[1]) // garde d'exposant, que pow() contournait dans Loom
	}
	var ints [3]*big.Int
	for i, a := range args {
		v, ok := a.(*big.Int)
		if !ok {
			return nil, fmt.Errorf("pow() 3rd argument not allowed unless all arguments are integers")
		}
		ints[i] = v
	}
	base, exp, mod := ints[0], ints[1], ints[2]
	if mod.Sign() == 0 {
		return nil, &calcErr{"pow() 3rd argument cannot be 0"}
	}
	m := new(big.Int).Abs(mod)
	b := new(big.Int).Mod(base, m)
	if exp.Sign() < 0 {
		if b = new(big.Int).ModInverse(b, m); b == nil {
			return nil, &calcErr{"base is not invertible for the given modulus"}
		}
	}
	r := new(big.Int).Exp(b, new(big.Int).Abs(exp), m)
	if mod.Sign() < 0 && r.Sign() != 0 {
		r.Add(r, mod)
	}
	return r, nil
}

func fSign(args []any) (any, error) {
	if err := arity("sign", args, 1, 1); err != nil {
		return nil, err
	}
	if i, ok := args[0].(*big.Int); ok {
		return big.NewInt(int64(i.Sign())), nil
	}
	x := args[0].(float64)
	switch {
	case x > 0:
		return big.NewInt(1), nil
	case x < 0:
		return big.NewInt(-1), nil
	}
	return big.NewInt(0), nil
}

func nonNegInt(v any, what string) (*big.Int, error) {
	i, err := asInt(v)
	if err != nil {
		return nil, err
	}
	if i.Sign() < 0 {
		return nil, &calcErr{what + " must be a non-negative integer"}
	}
	return i, nil
}

var bigMax = big.NewInt(maxExponent)

func fFactorial(args []any) (any, error) {
	if err := arity("factorial", args, 1, 1); err != nil {
		return nil, err
	}
	n, err := asInt(args[0])
	if err != nil {
		return nil, err
	}
	if n.Sign() < 0 {
		return nil, &calcErr{"factorial() not defined for negative values"}
	}
	if n.Cmp(bigMax) > 0 {
		return nil, tooBig(n)
	}
	return new(big.Int).MulRange(1, n.Int64()), nil
}

// fallingProduct rend n*(n-1)*...*(n-k+1), k <= maxExponent.
func fallingProduct(n *big.Int, k int64) *big.Int {
	r := big.NewInt(1)
	t := new(big.Int)
	for i := int64(0); i < k; i++ {
		r.Mul(r, t.Sub(n, big.NewInt(i)))
	}
	return r
}

func fComb(args []any) (any, error) {
	if err := arity("comb", args, 2, 2); err != nil {
		return nil, err
	}
	n, err := nonNegInt(args[0], "n")
	if err != nil {
		return nil, err
	}
	k, err := nonNegInt(args[1], "k")
	if err != nil {
		return nil, err
	}
	if k.Cmp(n) > 0 {
		return big.NewInt(0), nil
	}
	if rest := new(big.Int).Sub(n, k); rest.Cmp(k) < 0 {
		k = rest
	}
	if k.Cmp(bigMax) > 0 {
		return nil, tooBig(k)
	}
	return new(big.Int).Quo(fallingProduct(n, k.Int64()), new(big.Int).MulRange(1, k.Int64())), nil
}

func fPerm(args []any) (any, error) {
	if err := arity("perm", args, 1, 2); err != nil {
		return nil, err
	}
	n, err := nonNegInt(args[0], "n")
	if err != nil {
		return nil, err
	}
	k := n
	if len(args) == 2 {
		if k, err = nonNegInt(args[1], "k"); err != nil {
			return nil, err
		}
	}
	if k.Cmp(n) > 0 {
		return big.NewInt(0), nil
	}
	if k.Cmp(bigMax) > 0 {
		return nil, tooBig(k)
	}
	return fallingProduct(n, k.Int64()), nil
}

func fGcdLcm(lcm bool) calcFunc {
	return func(args []any) (any, error) {
		acc := big.NewInt(0)
		if lcm {
			acc = big.NewInt(1)
		}
		for _, a := range args {
			v, err := asInt(a)
			if err != nil {
				return nil, err
			}
			v = new(big.Int).Abs(v)
			if !lcm {
				acc = new(big.Int).GCD(nil, nil, acc, v)
				continue
			}
			if v.Sign() == 0 || acc.Sign() == 0 {
				acc = big.NewInt(0)
				continue
			}
			g := new(big.Int).GCD(nil, nil, acc, v)
			acc = new(big.Int).Mul(new(big.Int).Quo(acc, g), v)
		}
		return acc, nil
	}
}

// fHypot : racine de la somme des carrés calculée sur 256 bits puis arrondie une fois,
// comme le hypot correctement arrondi de Python 3.13.
func fHypot(args []any) (any, error) {
	acc := new(big.Float).SetPrec(256)
	nan := false
	for _, a := range args {
		x, err := toFloat(a)
		if err != nil {
			return nil, err
		}
		if math.IsInf(x, 0) {
			return math.Inf(1), nil
		}
		if math.IsNaN(x) {
			nan = true
			continue
		}
		v := new(big.Float).SetPrec(256).SetFloat64(x)
		acc.Add(acc, v.Mul(v, v))
	}
	if nan {
		return math.NaN(), nil
	}
	r, _ := new(big.Float).SetPrec(256).Sqrt(acc).Float64()
	return r, nil
}

// neumaier : sum() de Python 3.12+ sur des flottants (somme compensée).
func neumaier(v []float64) float64 {
	sum, c := 0.0, 0.0
	for _, x := range v {
		t := sum + x
		if math.Abs(sum) >= math.Abs(x) {
			c += (sum - t) + x
		} else {
			c += (x - t) + sum
		}
		sum = t
	}
	if c != 0 && !math.IsInf(c, 0) && !math.IsNaN(c) {
		sum += c
	}
	return sum
}

// aggregate applique un agrégat à une colonne (`calc.py:251-259`, `calc.py:325-340`).
func aggregate(name string, col *column) (any, error) {
	switch name {
	case "sum", "avg", "mean", "count", "min", "max":
	default:
		return nil, Errorf("%s n'accepte pas une colonne (agrégats : %s)", name, aggList)
	}
	if name == "count" {
		n := 0
		for _, c := range col.values {
			if s, ok := c.(string); ok && trimPy(s) != "" {
				n++
			}
		}
		return float64(n), nil
	}
	var nums []float64
	for _, c := range col.values {
		if f, ok := toNumber(c); ok {
			nums = append(nums, f)
		}
	}
	if len(nums) == 0 {
		if name == "min" || name == "max" {
			return nil, Errorf("colonne %s : aucune valeur numérique", pyStrRepr(col.name))
		}
		return 0.0, nil
	}
	switch name {
	case "sum":
		return neumaier(nums), nil
	case "avg", "mean":
		return neumaier(nums) / float64(len(nums)), nil
	}
	best := nums[0]
	for _, x := range nums[1:] {
		if (name == "min" && x < best) || (name == "max" && x > best) {
			best = x
		}
	}
	return best, nil
}

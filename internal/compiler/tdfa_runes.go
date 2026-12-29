package compiler

import (
	"regexp/syntax"
	"slices"
	"unicode/utf8"

	"github.com/KromDaniel/regengo/internal/codegen"
	"github.com/dave/jennifer/jen"
)

// The first 128 columns keep their direct byte indices. Above ASCII, only
// rune range boundaries can change the set of matching instructions. Reuse
// one column for all intervals with the same set, even in large classes
// such as \p{L}. Each column has one representative rune for construction.
type tdfaAlphabet struct {
	symbols []rune
	ends    []rune // inclusive upper bounds of non-ASCII intervals
	columns []int  // table column for each interval
}

func newTDFAAlphabet(prog *syntax.Prog) tdfaAlphabet {
	a := tdfaAlphabet{symbols: make([]rune, MaxASCIIRune)}
	for i := range a.symbols {
		a.symbols[i] = rune(i)
	}
	if isASCIIProgram(prog) {
		return a
	}

	a.ends = append(a.ends, utf8.MaxRune)
	for _, inst := range prog.Inst {
		// Any and AnyNotNL match every non-ASCII rune.
		if inst.Op != syntax.InstRune && inst.Op != syntax.InstRune1 {
			continue
		}
		for i := 0; i < len(inst.Rune); i += 2 {
			lo, hi := inst.Rune[i], inst.Rune[i]
			if i+1 < len(inst.Rune) {
				hi = inst.Rune[i+1]
			}
			if lo > MaxASCIIRune {
				a.ends = append(a.ends, lo-1)
			}
			if hi >= MaxASCIIRune {
				a.ends = append(a.ends, hi)
			}
		}
	}
	slices.Sort(a.ends)
	a.ends = slices.Compact(a.ends)

	seen := make(map[string]int)
	matches := make([]byte, len(prog.Inst))
	for _, r := range a.ends {
		clear(matches)
		for i := range prog.Inst {
			inst := &prog.Inst[i]
			if (inst.Op == syntax.InstRune || inst.Op == syntax.InstRune1) && inst.MatchRune(r) {
				matches[i] = 1
			}
		}
		column, ok := seen[string(matches)]
		if !ok {
			column = len(a.symbols)
			seen[string(matches)] = column
			a.symbols = append(a.symbols, r)
		}
		a.columns = append(a.columns, column)
	}
	return a
}

func (g *TDFAGenerator) generateRuneTables() {
	if len(g.alphabet.ends) == 0 {
		return
	}
	ends := make([]jen.Code, len(g.alphabet.ends))
	columns := make([]jen.Code, len(ends))
	for i, r := range g.alphabet.ends {
		ends[i] = jen.Lit(r)
		columns[i] = jen.Lit(g.alphabet.columns[i])
	}
	g.compiler.file.Var().Id(g.getVarName("runeEnds")).Op("=").Index().Rune().Values(ends...)
	g.compiler.file.Var().Id(g.getVarName("runeColumns")).Op("=").Index().Int().Values(columns...)
}

// generateReadColumn consumes one rune and leaves i at the next byte boundary.
func (g *TDFAGenerator) generateReadColumn() jen.Code {
	read := jen.Id("c").Op(":=").Int().Call(jen.Id(codegen.InputName).Index(jen.Id("i"))).Line()
	if len(g.alphabet.ends) == 0 {
		return read.If(jen.Id("c").Op(">=").Lit(MaxASCIIRune)).Block(jen.Break()).Line().Id("i").Op("++")
	}
	decode := "DecodeRuneInString"
	if g.isBytes {
		decode = "DecodeRune"
	}
	return read.If(jen.Id("c").Op("<").Lit(MaxASCIIRune)).Block(
		jen.Id("i").Op("++"),
	).Else().Block(
		jen.List(jen.Id("r"), jen.Id("width")).Op(":=").Qual("unicode/utf8", decode).Call(jen.Id(codegen.InputName).Index(jen.Id("i").Op(":"))),
		jen.Id("i").Op("+=").Id("width"),
		jen.List(jen.Id("interval"), jen.Id("_")).Op(":=").Qual("slices", "BinarySearch").Call(jen.Id(g.getVarName("runeEnds")), jen.Id("r")),
		jen.Id("c").Op("=").Id(g.getVarName("runeColumns")).Index(jen.Id("interval")),
	)
}

// ASCII offsets already count bytes. A rune-aware program needs a ring
// only if a transition or accept action reaches back across a rune.
func (g *TDFAGenerator) tagHistorySize() int {
	if len(g.alphabet.ends) == 0 {
		return 0
	}
	furthest := 0
	for _, actions := range g.tagActions {
		for _, list := range actions {
			for _, a := range list {
				furthest = max(furthest, a.Offset)
			}
		}
	}
	for _, list := range g.acceptActions {
		for _, a := range list {
			furthest = max(furthest, a.Offset)
		}
	}
	if furthest == 0 {
		return 0
	}
	return furthest + 1
}

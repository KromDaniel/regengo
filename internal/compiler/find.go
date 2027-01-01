package compiler

import (
	"fmt"
	"regexp/syntax"

	"github.com/KromDaniel/regengo/internal/codegen"
	"github.com/dave/jennifer/jen"
)

// Both capture engines return the span in the original input. The public
// Find methods start at zero, while replacement can resume after a match
// without losing the left context needed by anchors and word boundaries.
func (c *Compiler) generateFindMethods(structName string, isBytes bool, code []jen.Code) {
	kind, inputType := "String", jen.String()
	if isBytes {
		kind, inputType = "Bytes", jen.Index().Byte()
	}
	internal := "find" + kind + "Internal"
	reuse := "Find" + kind + "Reuse"

	c.method(internal).
		Params(jen.Id(codegen.InputName).Add(inputType), jen.Id("from").Int(), jen.Id("r").Op("*").Id(structName)).
		Params(jen.Int(), jen.Int(), jen.Bool()).
		Block(code...)

	c.method(reuse).
		Params(jen.Id(codegen.InputName).Add(inputType), jen.Id("dst").Op("*").Id(structName)).
		Params(jen.Op("*").Id(structName), jen.Bool()).
		Block(
			// Allocate a result only after a match, even when dst is nil.
			jen.Var().Id("scratch").Id(structName),
			jen.Id("r").Op(":=").Id("dst"),
			jen.If(jen.Id("r").Op("==").Nil()).Block(
				jen.Id("r").Op("=").Op("&").Id("scratch"),
			),
			jen.List(jen.Id("_"), jen.Id("_"), jen.Id("ok")).Op(":=").Id(c.config.Name).Values().Dot(internal).Call(
				jen.Id(codegen.InputName), jen.Lit(0), jen.Id("r"),
			),
			jen.If(jen.Op("!").Id("ok")).Block(
				jen.Return(jen.Nil(), jen.False()),
			),
			jen.If(jen.Id("dst").Op("==").Nil()).Block(
				jen.Id("dst").Op("=").New(jen.Id(structName)),
				jen.Op("*").Id("dst").Op("=").Id("scratch"),
			),
			jen.Return(jen.Id("dst"), jen.True()),
		)

	c.method("Find"+kind).
		Params(jen.Id(codegen.InputName).Add(inputType)).
		Params(jen.Op("*").Id(structName), jen.Bool()).
		Block(
			jen.Return(jen.Id(c.config.Name).Values().Dot(reuse).Call(jen.Id(codegen.InputName), jen.Nil())),
		)
}

// generateFindAllStringFunction generates the FindAllString method with captures.
func (c *Compiler) generateFindAllStringFunction(structName string) error {
	// Generate FindAllStringAppend first
	code, err := c.generateFindAllAppendFunction(structName, false)
	if err != nil {
		return err
	}

	c.method("FindAllStringAppend").
		Params(jen.Id(codegen.InputName).String(), jen.Id("n").Int(), jen.Id("s").Index().Op("*").Id(structName)).
		Params(jen.Index().Op("*").Id(structName)).
		Block(code...)

	// Generate FindAllString that calls FindAllStringAppend
	c.file.Func().
		Params(jen.Id("r").Id(c.config.Name)).
		Id("FindAllString").
		Params(jen.Id(codegen.InputName).String(), jen.Id("n").Int()).
		Params(jen.Index().Op("*").Id(structName)).
		Block(
			jen.Return(jen.Id("r").Dot("FindAllStringAppend").Call(
				jen.Id(codegen.InputName),
				jen.Id("n"),
				jen.Nil(),
			)),
		)

	return nil
}

// generateFindAllBytesFunction generates the FindAllBytes method with captures.
func (c *Compiler) generateFindAllBytesFunction(structName string) error {
	// Generate FindAllBytesAppend first
	code, err := c.generateFindAllAppendFunction(structName, true)
	if err != nil {
		return err
	}

	c.method("FindAllBytesAppend").
		Params(jen.Id(codegen.InputName).Index().Byte(), jen.Id("n").Int(), jen.Id("s").Index().Op("*").Id(structName)).
		Params(jen.Index().Op("*").Id(structName)).
		Block(code...)

	// Generate FindAllBytes that calls FindAllBytesAppend
	c.file.Func().
		Params(jen.Id("r").Id(c.config.Name)).
		Id("FindAllBytes").
		Params(jen.Id(codegen.InputName).Index().Byte(), jen.Id("n").Int()).
		Params(jen.Index().Op("*").Id(structName)).
		Block(
			jen.Return(jen.Id("r").Dot("FindAllBytesAppend").Call(
				jen.Id(codegen.InputName),
				jen.Id("n"),
				jen.Nil(),
			)),
		)

	return nil
}

// generateFindAllAppendFunction generates the FindAllAppend logic with slice reuse.
func (c *Compiler) generateFindAllAppendFunction(structName string, isBytes bool) ([]jen.Code, error) {
	numCaptures := c.config.Program.NumCap

	// Enable capture checkpoint optimization
	c.generatingCaptures = true
	defer func() { c.generatingCaptures = false }()

	// Set generatingBytes flag for instruction generation
	c.generatingBytes = isBytes

	// Build initial code
	code := []jen.Code{
		jen.If(jen.Id("n").Op("==").Lit(0)).Block(jen.Return(jen.Id("s"))),
		jen.Id("result").Op(":=").Id("s"),
		jen.Id("base").Op(":=").Len(jen.Id("s")),
		jen.Id(codegen.InputLenName).Op(":=").Len(jen.Id(codegen.InputName)),
		jen.List(jen.Id("pos"), jen.Id("prevEnd")).Op(":=").List(jen.Lit(0), jen.Lit(-1)),
		jen.Id("searchStart").Op(":=").Lit(0),
	}

	// Initialize stacks and memoization
	code = append(code, c.generateFindAllStackInit(numCaptures)...)
	code = append(code, c.generateMemoizationInit()...)

	// Build the loop body
	loopBody := c.generateFindAllLoopSetup(numCaptures)
	loopBody = append(loopBody, c.generateFindAllBacktrackLogic()...)
	loopBody = append(loopBody, c.generateStepSelector()...)

	// Generate instructions with captures
	instructions, err := c.generateInstructionsForFindAllAppend(structName, isBytes)
	if err != nil {
		return nil, err
	}
	loopBody = append(loopBody, instructions...)

	// Add the loop
	code = append(code,
		jen.For(jen.True()).Block(loopBody...),
		jen.Return(jen.Id("result")),
	)

	return code, nil
}

// generateFindAllStackInit generates stack initialization code for FindAll functions.
// Handles both pooled and non-pooled modes, and per-capture vs array checkpointing.
func (c *Compiler) generateFindAllStackInit(numCaptures int) []jen.Code {
	if !c.needsBacktracking {
		return nil
	}

	var code []jen.Code
	if c.config.UsePool {
		// Per-capture mode doesn't need captureStack (captures saved on main stack)
		if !c.usePerCaptureCheckpointing {
			code = append(code, c.generatePooledCaptureStackInit()...)
		}
		code = append(code, c.generatePooledStackInitWithCaptures()...)
	} else {
		// Per-capture mode doesn't need captureStack
		if !c.usePerCaptureCheckpointing {
			code = append(code,
				jen.Id("captureStack").Op(":=").Make(jen.Index().Int(), jen.Lit(0), jen.Lit(16*numCaptures)),
			)
		}
		code = append(code,
			jen.Id(codegen.StackName).Op(":=").Make(jen.Index().Index(jen.Lit(StackEntrySizeWithCaptures)).Int(), jen.Lit(0), jen.Lit(32)),
		)
	}
	return code
}

// generateMemoizationInit generates memoization bit-vector initialization if needed.
func (c *Compiler) generateMemoizationInit() []jen.Code {
	if !c.useMemoization {
		return nil
	}

	if c.config.UsePool {
		return c.generatePooledVisitedInit()
	}

	numInst := len(c.config.Program.Inst)
	return []jen.Code{
		jen.Id("visitedSize").Op(":=").Lit(numInst).Op("*").Parens(jen.Id(codegen.InputLenName).Op("+").Lit(1)),
		jen.Id(codegen.VisitedName).Op(":=").Make(jen.Index().Uint32(), jen.Parens(jen.Id("visitedSize").Op("+").Lit(31)).Op("/").Lit(32)),
	}
}

// generateFindAllLoopSetup generates the loop body setup for FindAll functions.
// Includes match count check, anchored check, offset initialization, and stack resets.
func (c *Compiler) generateFindAllLoopSetup(numCaptures int) []jen.Code {
	loopBody := []jen.Code{
		jen.If(jen.Id("n").Op(">").Lit(0).Op("&&").Len(jen.Id("result")).Op("-").Id("base").Op(">=").Id("n")).Block(
			jen.Break(),
		),
	}

	if c.isAnchored {
		loopBody = append(loopBody,
			jen.If(jen.Id("searchStart").Op(">").Lit(0)).Block(jen.Break()),
		)
	}

	loopBody = append(loopBody,
		jen.If(jen.Id("searchStart").Op(">").Id(codegen.InputLenName)).Block(jen.Break()),
		jen.Id(codegen.OffsetName).Op(":=").Id("searchStart"),
		jen.Var().Id(codegen.CapturesName).Index(jen.Lit(numCaptures)).Int(),
	)

	// Reset stacks inside the loop
	if c.needsBacktracking {
		if !c.usePerCaptureCheckpointing {
			loopBody = append(loopBody,
				jen.Id("captureStack").Op("=").Id("captureStack").Index(jen.Empty(), jen.Lit(0)),
			)
		}
		loopBody = append(loopBody,
			jen.Id(codegen.StackName).Op("=").Id(codegen.StackName).Index(jen.Empty(), jen.Lit(0)),
		)
	}

	loopBody = append(loopBody,
		jen.Id(codegen.CapturesName).Index(jen.Lit(0)).Op("=").Id("searchStart"),
		jen.Id(codegen.NextInstructionName).Op(":=").Lit(int(c.config.Program.Start)),
		jen.Goto().Id(codegen.StepSelectName),
	)

	return loopBody
}

// generateFindAllBacktrackLogic generates the backtracking/fallback logic for FindAll.
// Handles per-capture checkpointing, array checkpointing, and no-backtracking modes.
func (c *Compiler) generateFindAllBacktrackLogic() []jen.Code {
	if !c.needsBacktracking {
		code := []jen.Code{
			jen.Id(codegen.TryFallbackName).Op(":"),
		}
		return append(code, c.generateFindAllNextAttempt()...)
	}

	if c.usePerCaptureCheckpointing {
		return c.generatePerCaptureBacktrack()
	}
	return c.generateArrayCheckpointBacktrack()
}

// generateFindAllNextAttempt emits the failure path of a FindAll attempt: stop
// when the attempt started at the end of the input, otherwise start the next
// attempt one rune later. The loop guard admits searchStart == l (the empty
// match at end of input), so the advance must be guarded here.
func (c *Compiler) generateFindAllNextAttempt() []jen.Code {
	return []jen.Code{
		jen.If(jen.Id("searchStart").Op(">=").Id(codegen.InputLenName)).Block(jen.Break()),
		c.generateAdvanceRune("searchStart", c.generatingBytes),
		jen.Continue(),
	}
}

// generatePerCaptureBacktrack generates backtrack logic for per-capture checkpointing mode.
func (c *Compiler) generatePerCaptureBacktrack() []jen.Code {
	return append([]jen.Code{
		jen.Id(codegen.TryFallbackName).Op(":"),
		jen.For(jen.Len(jen.Id(codegen.StackName)).Op(">").Lit(0)).Block(
			jen.Id("last").Op(":=").Id(codegen.StackName).Index(jen.Len(jen.Id(codegen.StackName)).Op("-").Lit(1)),
			jen.Id(codegen.StackName).Op("=").Id(codegen.StackName).Index(jen.Empty(), jen.Len(jen.Id(codegen.StackName)).Op("-").Lit(1)),
			// Check entry type: StackEntryPerCaptureRestore = capture restore, StackEntryAlt = Alt backtrack
			jen.If(jen.Id("last").Index(jen.Lit(2)).Op("==").Lit(StackEntryPerCaptureRestore)).Block(
				jen.Id(codegen.CapturesName).Index(jen.Id("last").Index(jen.Lit(1))).Op("=").Id("last").Index(jen.Lit(0)),
				jen.Continue(),
			),
			// Alt backtrack point
			jen.Id(codegen.OffsetName).Op("=").Id("last").Index(jen.Lit(0)),
			jen.Id(codegen.NextInstructionName).Op("=").Id("last").Index(jen.Lit(1)),
			jen.Goto().Id(codegen.StepSelectName),
		),
	}, c.generateFindAllNextAttempt()...)
}

// generateArrayCheckpointBacktrack generates backtrack logic for array checkpointing mode.
func (c *Compiler) generateArrayCheckpointBacktrack() []jen.Code {
	return []jen.Code{
		jen.Id(codegen.TryFallbackName).Op(":"),
		jen.If(jen.Len(jen.Id(codegen.StackName)).Op(">").Lit(0)).Block(
			jen.Id("last").Op(":=").Id(codegen.StackName).Index(jen.Len(jen.Id(codegen.StackName)).Op("-").Lit(1)),
			jen.Id(codegen.OffsetName).Op("=").Id("last").Index(jen.Lit(0)),
			jen.Id(codegen.NextInstructionName).Op("=").Id("last").Index(jen.Lit(1)),
			jen.Id(codegen.StackName).Op("=").Id(codegen.StackName).Index(jen.Empty(), jen.Len(jen.Id(codegen.StackName)).Op("-").Lit(1)),
			// Restore captures from checkpoint (selective checkpointing)
			jen.If(jen.Id("last").Index(jen.Lit(2)).Op("==").Lit(StackEntryCheckpoint).Op("&&").Len(jen.Id("captureStack")).Op(">").Lit(0)).Block(
				jen.Id("n").Op(":=").Len(jen.Id(codegen.CapturesName)),
				jen.Id("top").Op(":=").Len(jen.Id("captureStack")).Op("-").Id("n"),
				jen.Copy(jen.Id(codegen.CapturesName).Index(jen.Empty(), jen.Empty()), jen.Id("captureStack").Index(jen.Id("top"), jen.Empty())),
				jen.Id("captureStack").Op("=").Id("captureStack").Index(jen.Empty(), jen.Id("top")),
			),
			jen.Goto().Id(codegen.StepSelectName),
		).Else().Block(c.generateFindAllNextAttempt()...),
	}
}

// generateInstructionsForFindAllAppend generates instructions with slice reuse for FindAllAppend.
func (c *Compiler) generateInstructionsForFindAllAppend(structName string, isBytes bool) ([]jen.Code, error) {
	var code []jen.Code

	for i, inst := range c.config.Program.Inst {
		var instCode []jen.Code
		var err error

		if inst.Op == syntax.InstMatch {
			// Special handling for Match instruction with slice reuse
			instCode, err = c.generateMatchInstForFindAllAppend(uint32(i), structName, isBytes)
		} else if inst.Op == syntax.InstFail {
			// Special handling for Fail instruction - goto fallback instead of return
			label := jen.Id(codegen.InstructionName(uint32(i))).Op(":")
			instCode = []jen.Code{
				label,
				jen.Block(jen.Goto().Id(codegen.TryFallbackName)),
			}
		} else {
			// Use regular instruction generation for other instructions
			instCode, err = c.generateInstructionWithCaptures(uint32(i), &inst, structName, isBytes)
		}

		if err != nil {
			return nil, fmt.Errorf("failed to generate instruction %d: %w", i, err)
		}
		code = append(code, instCode...)
	}

	return code, nil
}

// generateMatchInstForFindAllAppend generates Match instruction with slice reuse.
func (c *Compiler) generateMatchInstForFindAllAppend(id uint32, structName string, isBytes bool) ([]jen.Code, error) {
	label := jen.Id(codegen.InstructionName(id)).Op(":")

	// Build field assignments for reusing existing element
	var fieldAssignments []jen.Code

	// Match field
	if isBytes {
		fieldAssignments = append(fieldAssignments,
			jen.Id("item").Dot("Match").Op("=").Id(codegen.InputName).Index(
				jen.Id(codegen.CapturesName).Index(jen.Lit(0)).Op(":").Id(codegen.CapturesName).Index(jen.Lit(1)),
			),
		)
	} else {
		fieldAssignments = append(fieldAssignments,
			jen.Id("item").Dot("Match").Op("=").String().Call(
				jen.Id(codegen.InputName).Index(
					jen.Id(codegen.CapturesName).Index(jen.Lit(0)).Op(":").Id(codegen.CapturesName).Index(jen.Lit(1)),
				),
			),
		)
	}

	usedNamesItem := make(map[string]bool)
	usedNamesItem["Match"] = true // Reserve for full match

	// Add capture group fields
	for i := 1; i < len(c.captureNames); i++ {
		fieldName := c.captureNames[i]
		if fieldName == "" {
			fieldName = fmt.Sprintf("Group%d", i)
		} else {
			fieldName = codegen.UpperFirst(fieldName)
		}
		// Handle collisions by adding group number suffix
		if usedNamesItem[fieldName] {
			fieldName = fmt.Sprintf("%s%d", fieldName, i)
		}
		usedNamesItem[fieldName] = true

		captureStart := i * 2
		captureEnd := i*2 + 1

		if isBytes {
			fieldAssignments = append(fieldAssignments,
				jen.If(
					jen.Id(codegen.CapturesName).Index(jen.Lit(captureStart)).Op("<=").Id(codegen.CapturesName).Index(jen.Lit(captureEnd)).
						Op("&&").Id(codegen.CapturesName).Index(jen.Lit(captureEnd)).Op("<=").Len(jen.Id(codegen.InputName)),
				).Block(
					jen.Id("item").Dot(fieldName).Op("=").Id(codegen.InputName).Index(
						jen.Id(codegen.CapturesName).Index(jen.Lit(captureStart)).Op(":").Id(codegen.CapturesName).Index(jen.Lit(captureEnd)),
					),
				).Else().Block(
					jen.Id("item").Dot(fieldName).Op("=").Nil(),
				),
			)
		} else {
			fieldAssignments = append(fieldAssignments,
				jen.If(
					jen.Id(codegen.CapturesName).Index(jen.Lit(captureStart)).Op("<=").Id(codegen.CapturesName).Index(jen.Lit(captureEnd)).
						Op("&&").Id(codegen.CapturesName).Index(jen.Lit(captureEnd)).Op("<=").Len(jen.Id(codegen.InputName)),
				).Block(
					jen.Id("item").Dot(fieldName).Op("=").String().Call(jen.Id(codegen.InputName).Index(
						jen.Id(codegen.CapturesName).Index(jen.Lit(captureStart)).Op(":").Id(codegen.CapturesName).Index(jen.Lit(captureEnd)),
					)),
				).Else().Block(
					jen.Id("item").Dot(fieldName).Op("=").Lit(""),
				),
			)
		}
	}

	// Item acquisition (reusing capacity) followed by the field assignments.
	acquire := []jen.Code{
		jen.Var().Id("item").Op("*").Id(structName),
		// Check if we can reuse from capacity
		jen.If(jen.Len(jen.Id("result")).Op("<").Cap(jen.Id("result"))).Block(
			// Extend slice and get existing pointer
			jen.Id("result").Op("=").Id("result").Index(jen.Empty(), jen.Len(jen.Id("result")).Op("+").Lit(1)),
			jen.Id("item").Op("=").Id("result").Index(jen.Len(jen.Id("result")).Op("-").Lit(1)),
			// If nil, allocate new
			jen.If(jen.Id("item").Op("==").Nil()).Block(
				jen.Id("item").Op("=").Op("&").Id(structName).Values(),
				jen.Id("result").Index(jen.Len(jen.Id("result")).Op("-").Lit(1)).Op("=").Id("item"),
			),
		).Else().Block(
			// Allocate new and append
			jen.Id("item").Op("=").Op("&").Id(structName).Values(),
			jen.Id("result").Op("=").Append(jen.Id("result"), jen.Id("item")),
		),
	}
	acquire = append(acquire, fieldAssignments...)

	// Set captures[1] to mark end of match
	blockCode := []jen.Code{
		jen.Id(codegen.CapturesName).Index(jen.Lit(1)).Op("=").Id(codegen.OffsetName),
	}

	// With memoization, the bits set on the success path of this match would
	// prune the next attempt at the match end (the next attempt can reach the
	// same (alt, end) states). Failure bits stay valid, so clear only the
	// states at the match end.
	if c.useMemoization {
		var altIDs []jen.Code
		for i, inst := range c.config.Program.Inst {
			if inst.Op == syntax.InstAlt {
				altIDs = append(altIDs, jen.Lit(i))
			}
		}
		if len(altIDs) > 0 {
			blockCode = append(blockCode,
				jen.For(jen.List(jen.Id("_"), jen.Id("altID")).Op(":=").Range().Index(jen.Op("...")).Int().Values(altIDs...)).Block(
					jen.Id("idx").Op(":=").Id("altID").Op("*").Parens(jen.Id(codegen.InputLenName).Op("+").Lit(1)).Op("+").Id(codegen.OffsetName),
					jen.Id(codegen.VisitedName).Index(jen.Id("idx").Op("/").Lit(32)).Op("&^=").Uint32().Call(jen.Lit(1)).Op("<<").Parens(jen.Id("idx").Op("%").Lit(32)),
				),
			)
		}
	}

	blockCode = append(blockCode,
		jen.Id("accept").Op(":=").True(),
		// An empty match at pos: reject it when it starts where the previous
		// match ended, and step the cursor one rune (stdlib allMatches).
		jen.If(jen.Id(codegen.OffsetName).Op("==").Id("pos")).Block(
			jen.If(jen.Id(codegen.CapturesName).Index(jen.Lit(0)).Op("==").Id("prevEnd")).Block(
				jen.Id("accept").Op("=").False(),
			),
			jen.If(jen.Id("pos").Op("<").Id(codegen.InputLenName)).Block(
				c.generateAdvanceRune("pos", isBytes),
			).Else().Block(
				jen.Id("pos").Op("++"),
			),
		).Else().Block(
			jen.Id("pos").Op("=").Id(codegen.OffsetName),
		),
		jen.Id("prevEnd").Op("=").Id(codegen.OffsetName),
		jen.If(jen.Id("accept")).Block(acquire...),
		jen.Id("searchStart").Op("=").Id("pos"),
		jen.Continue(),
	)

	return []jen.Code{
		label,
		jen.Block(blockCode...),
	}, nil
}

// generateFindReuseFunction generates the FindReuse logic with struct reuse.
func (c *Compiler) generateFindReuseFunction(structName string, isBytes bool) ([]jen.Code, error) {
	numCaptures := c.config.Program.NumCap

	// Enable capture checkpoint optimization
	c.generatingCaptures = true
	defer func() { c.generatingCaptures = false }()

	// Set generatingBytes flag for instruction generation
	c.generatingBytes = isBytes

	code := []jen.Code{
		// Initialize length
		jen.Id(codegen.InputLenName).Op(":=").Len(jen.Id(codegen.InputName)),
		// Initialize offset
		jen.Id(codegen.OffsetName).Op(":=").Id("from"),
	}
	if c.isAnchored {
		code = append(code, jen.If(jen.Id("from").Op(">").Lit(0)).Block(
			jen.Return(jen.Lit(0), jen.Lit(0), jen.False()),
		))
	}
	// Start offset of the current attempt; retries resume from here, not from
	// the offset where the last path died.
	code = append(code, c.attemptStartInit()...)
	code = append(code,
		// Initialize captures array (stack-allocated)
		jen.Var().Id(codegen.CapturesName).Index(jen.Lit(numCaptures)).Int(),
	)

	// Initialize capture checkpoint stack only if we have alternations and not using per-capture mode
	// Per-capture mode saves captures on the main stack, not a separate captureStack
	if c.needsBacktracking && !c.usePerCaptureCheckpointing {
		if c.config.UsePool {
			code = append(code, c.generatePooledCaptureStackInit()...)
		} else {
			// Initial capacity: 16 checkpoints * numCaptures
			code = append(code, jen.Id("captureStack").Op(":=").Make(jen.Index().Int(), jen.Lit(0), jen.Lit(16*numCaptures)))
		}
	}

	// Only add stack initialization if backtracking is needed
	// Uses [3]int for selective checkpointing: [offset, instruction, hasCheckpoint]
	if c.needsBacktracking {
		// Add stack initialization (pooled or regular)
		if c.config.UsePool {
			code = append(code, c.generatePooledStackInitWithCaptures()...)
		} else {
			code = append(code,
				jen.Id(codegen.StackName).Op(":=").Make(jen.Index().Index(jen.Lit(3)).Int(), jen.Lit(0), jen.Lit(32)),
			)
		}
	}

	// Initialize memoization bit-vector if needed (Optimization: Avoid exponential backtracking)
	// Uses bit-vector instead of map for O(1) check/set with zero allocations per operation
	if c.useMemoization {
		if c.config.UsePool {
			code = append(code, c.generatePooledVisitedInit()...)
		} else {
			numInst := len(c.config.Program.Inst)
			code = append(code,
				// visitedSize = numInst * (l + 1) bits, rounded up to uint32 words
				jen.Id("visitedSize").Op(":=").Lit(numInst).Op("*").Parens(jen.Id(codegen.InputLenName).Op("+").Lit(1)),
				jen.Id(codegen.VisitedName).Op(":=").Make(jen.Index().Uint32(), jen.Parens(jen.Id("visitedSize").Op("+").Lit(31)).Op("/").Lit(32)),
			)
		}
	}

	code = append(code,
		// Set captures[0] to mark start of first match attempt
		jen.Id(codegen.CapturesName).Index(jen.Lit(0)).Op("=").Id("from"),
		// Initialize next instruction
		jen.Id(codegen.NextInstructionName).Op(":=").Lit(int(c.config.Program.Start)),
		// Jump to step selector
		jen.Goto().Id(codegen.StepSelectName),
	)

	// Add backtracking logic
	// Only if backtracking is needed
	if c.needsBacktracking {
		code = append(code, c.generateBacktrackingWithCaptures(isBytes)...)
	} else {
		// For patterns without backtracking:
		fallback := []jen.Code{jen.Id(codegen.TryFallbackName).Op(":")}

		// If not anchored, we must retry from the next attempt start
		fallback = append(fallback, c.generateRetryBlock(retryOpts{withCaptures: true, isBytes: isBytes})...)

		fallback = append(fallback, jen.Return(jen.Lit(0), jen.Lit(0), jen.False()))
		code = append(code, fallback...)
	}

	// Add step selector
	code = append(code, c.generateStepSelector()...)

	// Generate instructions with captures and reuse
	instructions, err := c.generateInstructionsWithCapturesReuse(structName, isBytes)
	if err != nil {
		return nil, err
	}
	code = append(code, instructions...)

	return code, nil
}

// generateInstructionsWithCapturesReuse generates code for all instructions with capture support and struct reuse.
func (c *Compiler) generateInstructionsWithCapturesReuse(structName string, isBytes bool) ([]jen.Code, error) {
	var code []jen.Code

	for i, inst := range c.config.Program.Inst {
		var instCode []jen.Code
		var err error

		if inst.Op == syntax.InstMatch {
			// Special handling for Match instruction with struct reuse
			instCode, err = c.generateMatchInstWithCapturesReuse(uint32(i), isBytes)
		} else {
			// Use regular instruction generation for other instructions
			instCode, err = c.generateInstructionWithCaptures(uint32(i), &inst, structName, isBytes)
		}

		if err != nil {
			return nil, fmt.Errorf("failed to generate instruction %d: %w", i, err)
		}
		code = append(code, instCode...)
	}

	return code, nil
}

// generateMatchInstWithCapturesReuse generates code for InstMatch with struct reuse.
func (c *Compiler) generateMatchInstWithCapturesReuse(id uint32, isBytes bool) ([]jen.Code, error) {
	label := jen.Id(codegen.InstructionName(id)).Op(":")

	// Build field assignments for the result struct
	var fieldAssignments []jen.Code

	// Match field
	if isBytes {
		fieldAssignments = append(fieldAssignments,
			jen.Id("r").Dot("Match").Op("=").Id(codegen.InputName).Index(
				jen.Id(codegen.CapturesName).Index(jen.Lit(0)).Op(":").Id(codegen.CapturesName).Index(jen.Lit(1)),
			),
		)
	} else {
		fieldAssignments = append(fieldAssignments,
			jen.Id("r").Dot("Match").Op("=").String().Call(
				jen.Id(codegen.InputName).Index(
					jen.Id(codegen.CapturesName).Index(jen.Lit(0)).Op(":").Id(codegen.CapturesName).Index(jen.Lit(1)),
				),
			),
		)
	}

	usedNamesReuse := make(map[string]bool)
	usedNamesReuse["Match"] = true // Reserve for full match

	// Add capture group fields
	for i := 1; i < len(c.captureNames); i++ {
		fieldName := c.captureNames[i]
		if fieldName == "" {
			fieldName = fmt.Sprintf("Group%d", i)
		} else {
			fieldName = codegen.UpperFirst(fieldName)
		}
		// Handle collisions by adding group number suffix
		if usedNamesReuse[fieldName] {
			fieldName = fmt.Sprintf("%s%d", fieldName, i)
		}
		usedNamesReuse[fieldName] = true

		captureStart := i * 2
		captureEnd := i*2 + 1

		if isBytes {
			fieldAssignments = append(fieldAssignments,
				jen.If(
					jen.Id(codegen.CapturesName).Index(jen.Lit(captureStart)).Op("<=").Id(codegen.CapturesName).Index(jen.Lit(captureEnd)).
						Op("&&").Id(codegen.CapturesName).Index(jen.Lit(captureEnd)).Op("<=").Len(jen.Id(codegen.InputName)),
				).Block(
					jen.Id("r").Dot(fieldName).Op("=").Id(codegen.InputName).Index(
						jen.Id(codegen.CapturesName).Index(jen.Lit(captureStart)).Op(":").Id(codegen.CapturesName).Index(jen.Lit(captureEnd)),
					),
				).Else().Block(
					jen.Id("r").Dot(fieldName).Op("=").Nil(),
				),
			)
		} else {
			fieldAssignments = append(fieldAssignments,
				jen.If(
					jen.Id(codegen.CapturesName).Index(jen.Lit(captureStart)).Op("<=").Id(codegen.CapturesName).Index(jen.Lit(captureEnd)).
						Op("&&").Id(codegen.CapturesName).Index(jen.Lit(captureEnd)).Op("<=").Len(jen.Id(codegen.InputName)),
				).Block(
					jen.Id("r").Dot(fieldName).Op("=").String().Call(jen.Id(codegen.InputName).Index(
						jen.Id(codegen.CapturesName).Index(jen.Lit(captureStart)).Op(":").Id(codegen.CapturesName).Index(jen.Lit(captureEnd)),
					)),
				).Else().Block(
					jen.Id("r").Dot(fieldName).Op("=").Lit(""),
				),
			)
		}
	}

	// Build the block with struct reuse logic
	blockCode := []jen.Code{
		// Set captures[1] to mark end of match
		jen.Id(codegen.CapturesName).Index(jen.Lit(1)).Op("=").Id(codegen.OffsetName),
	}

	// Add field assignments
	blockCode = append(blockCode, fieldAssignments...)

	// Return the result
	blockCode = append(blockCode, jen.Return(jen.Id(codegen.CapturesName).Index(jen.Lit(0)), jen.Id(codegen.OffsetName), jen.True()))

	return []jen.Code{
		label,
		jen.Block(blockCode...),
	}, nil
}

// generateInstructionWithCaptures generates code for a single instruction with capture support.
func (c *Compiler) generateInstructionWithCaptures(id uint32, inst *syntax.Inst, structName string, isBytes bool) ([]jen.Code, error) {
	label := jen.Id(codegen.InstructionName(id)).Op(":")

	switch inst.Op {
	case syntax.InstMatch:
		return c.generateMatchInstWithCaptures(label, structName, isBytes)

	case syntax.InstCapture:
		return c.generateCaptureInst(label, inst)

	case syntax.InstFail:
		return []jen.Code{
			label,
			jen.Block(jen.Return(jen.Lit(0), jen.Lit(0), jen.False())),
		}, nil

	case syntax.InstRune:
		return c.generateRuneInst(label, inst)

	case syntax.InstRune1:
		return c.generateRune1Inst(label, inst)

	case syntax.InstRuneAny:
		return c.generateRuneAnyInst(label, inst)

	case syntax.InstRuneAnyNotNL:
		return c.generateRuneAnyNotNLInst(label, inst)

	case syntax.InstAlt:
		return c.generateAltInst(label, inst, id)

	case syntax.InstAltMatch:
		return c.generateAltMatchInst(label, inst)

	case syntax.InstEmptyWidth:
		return c.generateEmptyWidthInst(label, inst)

	case syntax.InstNop:
		return c.generateNopInst(label, inst)

	default:
		return nil, fmt.Errorf("unsupported instruction type: %v", inst.Op)
	}
}

// generateMatchInstWithCaptures generates code for InstMatch with capture extraction.
func (c *Compiler) generateMatchInstWithCaptures(label *jen.Statement, structName string, isBytes bool) ([]jen.Code, error) {
	// Build struct fields from captures array
	structFields := jen.Dict{}

	if isBytes {
		// Zero-copy []byte view
		structFields[jen.Id("Match")] = jen.Id(codegen.InputName).Index(
			jen.Id(codegen.CapturesName).Index(jen.Lit(0)).Op(":").Id(codegen.CapturesName).Index(jen.Lit(1)),
		)
	} else {
		// String (may need conversion from []byte)
		structFields[jen.Id("Match")] = jen.String().Call(
			jen.Id(codegen.InputName).Index(
				jen.Id(codegen.CapturesName).Index(jen.Lit(0)).Op(":").Id(codegen.CapturesName).Index(jen.Lit(1)),
			),
		)
	}

	usedNames := make(map[string]bool)
	usedNames["Match"] = true // Reserve for full match

	// Add capture group fields (skip group 0)
	for i := 1; i < len(c.captureNames); i++ {
		fieldName := c.captureNames[i]
		if fieldName == "" {
			fieldName = fmt.Sprintf("Group%d", i)
		} else {
			fieldName = codegen.UpperFirst(fieldName)
		}
		// Handle collisions by adding group number suffix
		if usedNames[fieldName] {
			fieldName = fmt.Sprintf("%s%d", fieldName, i)
		}
		usedNames[fieldName] = true

		captureStart := i * 2
		captureEnd := i*2 + 1

		// Generate a ternary-like expression using function call to handle invalid captures
		// If start > end (invalid capture), use empty string/slice
		if isBytes {
			structFields[jen.Id(fieldName)] = jen.Func().Params().Index().Byte().Block(
				jen.If(
					jen.Id(codegen.CapturesName).Index(jen.Lit(captureStart)).Op("<=").Id(codegen.CapturesName).Index(jen.Lit(captureEnd)).
						Op("&&").Id(codegen.CapturesName).Index(jen.Lit(captureEnd)).Op("<=").Len(jen.Id(codegen.InputName)),
				).Block(
					jen.Return(jen.Id(codegen.InputName).Index(
						jen.Id(codegen.CapturesName).Index(jen.Lit(captureStart)).Op(":").Id(codegen.CapturesName).Index(jen.Lit(captureEnd)),
					)),
				),
				jen.Return(jen.Nil()),
			).Call()
		} else {
			structFields[jen.Id(fieldName)] = jen.Func().Params().String().Block(
				jen.If(
					jen.Id(codegen.CapturesName).Index(jen.Lit(captureStart)).Op("<=").Id(codegen.CapturesName).Index(jen.Lit(captureEnd)).
						Op("&&").Id(codegen.CapturesName).Index(jen.Lit(captureEnd)).Op("<=").Len(jen.Id(codegen.InputName)),
				).Block(
					jen.Return(jen.String().Call(jen.Id(codegen.InputName).Index(
						jen.Id(codegen.CapturesName).Index(jen.Lit(captureStart)).Op(":").Id(codegen.CapturesName).Index(jen.Lit(captureEnd)),
					))),
				),
				jen.Return(jen.Lit("")),
			).Call()
		}
	}

	return []jen.Code{
		label,
		jen.Block(
			// Set captures[1] to mark end of match
			jen.Id(codegen.CapturesName).Index(jen.Lit(1)).Op("=").Id(codegen.OffsetName),
			jen.Return(
				jen.Op("&").Id(structName).Values(structFields),
				jen.True(),
			),
		),
	}, nil
}

# SECL compiler

The SECL compiler turns a rule expression into a closure. It has three stages,
over four packages:

```
source ──parse──▶ AST ──passes──▶ AST ──compile──▶ evaluators
         parser   ast    pass     ast    eval
```

- `parser` — a hand written recursive descent parser, one function per
  precedence level (`parser.go`), pulling tokens from a scanner (`scanner.go`).
  It reports every syntax error it finds, with a position, a message and an
  optional hint (`errors.go`). `ParsingContext.BuildRule`, `BuildMacro` and
  `BuildExpression` are the entry points of the compiler; the context caches the
  trees of the rules.
- `ast` — the AST. One type per construct of the language, all implementing
  `ast.Node`, and the `ast.Position` of the nodes. No dependency on
  the parser, no dependency on the evaluators.
- `pass` — the compilation passes, each rewriting in place a copy of the tree:
  the resolution of the identifiers referring to macros and constants, then of
  the names left to fields, then of the matches with a literal to equalities
  with a pattern, then of the patterns compared with the glob fields of the
  model to globs. The tree a compiled rule keeps for the analyses (approvers,
  discarders, partials) is then rewritten in negation normal form and its
  boolean literals folded.
- `eval` — the evaluators, and their construction from the AST (`compile.go`).
  `eval.Compile` walks the AST, type checks it against a `Model`, and returns a
  tree of closures. `eval.Rule` holds the AST of a rule, runs the passes over
  it and compiles the result on `GenEvaluator`.

## Conventions

- **Adding a construct to the language** means touching the three packages: a
  token in `token.go` and `scanner.go` if it needs one, a parsing function at the
  right precedence level in `parser.go`, a node type in `ast` with its `copy`,
  `editChildren` and `doChildren` methods and its case in `Sprint`, and a case
  in `compile.go`.
- **The parser looks one token ahead and never backtracks.** A new construct
  should be recognizable from its first token, or from the token following an
  operand for a postfix one (a call, an index).
- **Nodes carry their source position** (`ast.Meta`), and the position of a node
  is the position of its first token. Compilation errors are reported at those
  positions, and evaluators embed the offset of the literal they come from —
  a wrong position silently corrupts error messages and rule filters.
- **Don't resolve names in the parser.** Whether an identifier is a field, a
  constant, a macro or an iterator depends on the `Model` and the `Opts`, which
  are only known at compile time. The AST keeps names as written, a dotted or
  subscripted name being a chain of selectors and subscripts over an
  identifier; the passes resolve them.
- **Copy a tree before modifying it.** A tree is cached per expression, shared
  by the rules using it, and the tree of a macro is inserted in every rule
  referring to it. The passes run over a copy (`pass.Run`) and modify it in
  place, and a tree inserted in another one is copied first (`ast.DeepCopy`).

## Testing

`parser/parser_test.go` asserts the shape of the tree with `ast.Sprint`, which
renders it as an s-expression, and the rendering of syntax errors with
`ErrorList.Format`. Prefer them to hand-written structural assertions.

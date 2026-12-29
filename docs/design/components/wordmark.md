---
component: wordmark
package: internal/ui
since: 0.4.0
family: layout
renderer: freeze
exports: [RenderWordmark, WriteWordmark, RenderMark]
---

# Wordmark

> The SageOx logo (mark and word) in braille, with optional version line. Used by `ox doctor` and other "destination" commands.

## When to use

Commands that anchor a moment: `ox doctor`, `ox init` success screen, release banners. The logo is one green, `theme.ColorAccent`: the logo's own on-dark green on a dark terminal and its on-light green on a light one.

## When NOT to use

Routine command output. The wordmark is six lines of vertical space — it earns that cost only when the command is a destination, not a step in a pipeline. Don't print it from automation paths or in non-interactive output.

## Anatomy

`ox dev catalog --component=wordmark`. See it in action with `ox doctor`.

## API

Source: [`internal/ui/wordmark.go`](../../../internal/ui/wordmark.go)

```go
ui.RenderWordmark(version string, fixMode bool) string
ui.WriteWordmark(w io.Writer, version string, fixMode bool)
ui.RenderMark() []string
```

Pass `version=""` to render the wordmark alone (no version line). Pass `fixMode=true` to append a dim `— fix mode` tag to the version.

The logo is drawn from a 106 by 24 bitmap in the source file, taken from the design system's horizontal lockup. `RenderMark` is the SageOx mark on its own: 6 rows of 12 columns, in braille, for a spot beside other text (`ox login`'s success block, and the header of bare `ox`). It is drawn from a 24 by 24 bitmap in the same file, in the mark's own proportions; edit the bitmap, not the braille.

## Accessibility & fallbacks

- Under `NO_COLOR=1` the logo is the same characters, unstyled.
- Width is fixed at 53 columns, so it fits an 80-column terminal. The mark is 12.
- Both need braille glyphs (U+2800 block), which every font that draws the [Spinner](spinner.md) already has.

## Tests

`internal/ui/wordmark_test.go`, and indirectly through `cmd/ox/doctor_header.go` and the catalog drift-check test.

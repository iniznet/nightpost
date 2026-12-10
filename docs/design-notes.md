# Design notes

Reference behaviour that a reader needs once, not on every pass through
`DESIGN.md`: the responsive breakpoint, the motion policy, and the one known
gap in the screenshot set. Every rule and ban stays in `DESIGN.md`.

## Responsive

One breakpoint at 720px. The sticky bar keeps both lines; scope controls reach
44px on touch. Wide tables scroll inside their own box, never the page.

## Motion

Hover states only. No entrances, no scroll effects — an ops tool must not move
under an on-call reader.

## Known gap

`docs/screenshots/*` predate this shell. Regenerating them needs a human
browser session; the file names and capture paths stay the same.

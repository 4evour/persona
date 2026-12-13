# Persona prelude

Components every Persona Mac screen shares, so screens stay consistent with the design system's page, section, card,
row, pill, empty and error patterns (docs/design/DESIGN_SYSTEM.md) and draw the web client's tokens (DESIGN.md):

- Colour constants `cPage`, `cCanvas`, `cSurface`, `cInset`, `cHover`, `cHover2`, `cInk`, `cInk2`, `cInk3`, `cNav`, `cLine`,
  `cLineStrong`, `cField`, `cAccent`, `cAccentInk`, `cBadge`, `cGreen`, `cOrange`, `cRed` (and their `…Tint`s): light|dark
  pairs with the web's values, the same in the app and in `loomc shot`. `pageInset` (32) is the content inset.
- `Page(title, subtitle)` with `slot actions` and content: the web's framed main panel (canvas margin, hairline, 14 pt
  corners) and its 56 pt header.
- `SectionTitle(text)`, `Card { … }`, `Row(title, subtitle, trailing)` with `slot leading`.
- `Pill(text, tone)`: `tone` is `secondary`, `accent`, `green`, `orange` or `red`. `CountBadge(n)`.
- Buttons, tapped with `.onTap { … }`: `SecondaryButton` (the default), `PrimaryButton` (ink, once per view),
  `AccentButton` (the one blue call to action), `QuietButton`, `DangerButton`, `IconButton(symbol, label)`. Each takes
  `title` and an optional `symbol`. Do not make every action blue.
- `PersonaAvatar(size)`, `EmptyState(text)`, `ErrorBanner(text)`.

Screens reach the hub only through `import hub` (`hub.get`, `hub.post`, …) and the app through `import app`.
The host calls `on appear()` when a screen is shown, `on hubEvent(type, event)` for every event of the hub's socket and
sets the `params` slot (the route's parameters) before `appear`.

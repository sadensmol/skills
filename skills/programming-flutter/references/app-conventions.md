# App-Wide Conventions

Read this when you add or change a screen, route, list, form, image, theme, user-visible string,
adaptive layout, accessibility label, app-level error handler or logging.

- **Theming:** centralize in `core/theme`; never hard-code colors, radii, or text styles in widgets. Material 3 + `ColorScheme.fromSeed`; design tokens (spacings, radii, durations) in a `ThemeExtension`, not global constants.
- **Navigation:** `go_router`; route paths as constants in one file, never strings at call sites; gate auth/feature flags with `redirect`, not `if (!loggedIn)` inside screens. `context.go` replaces the stack, `context.push` pushes.
- **Lists:** anything that can grow uses a lazy builder (`ListView.builder`, `SliverList.builder`) with `itemCount` and a stable `ValueKey` on items; nested scrolling uses `CustomScrollView` + slivers.
- **Images:** always set `cacheWidth`/`cacheHeight` to the displayed size; remote images use `cached_network_image`.
- **Forms:** dispose every controller and focus node; set `keyboardType`, `textInputAction`, `autofillHints`; validators return a message or `null`, never throw; add a form library only past ~5 fields with cross-field rules.
- **Errors:** wire `FlutterError.onError`, `PlatformDispatcher.instance.onError`, and a release `ErrorWidget.builder` to the logger and crash reporter; never swallow an error — log, report, show a visible error state.
- **Accessibility:** tap targets ≥ 48×48; `Semantics`/`tooltip` on interactive icons (a bare `GestureDetector` on an `Icon` is invisible to screen readers); never cap text scaling.
- **i18n:** `flutter_localizations` + `gen_l10n`; no hand-rolled translation maps, no raw user-visible strings.
- **Adaptive:** breakpoints at 600 / 840; branch on `Theme.of(context).platform` or `kIsWeb`, never `dart:io` `Platform.isXXX` (crashes on web); `SafeArea` at the root.
- **Logging:** no `print` — `logger` or `debugPrint`.

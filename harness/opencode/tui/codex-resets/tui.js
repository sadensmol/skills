import { effect as _$effect } from "@opentui/solid";
import { createComponent as _$createComponent } from "@opentui/solid";
import { insertNode as _$insertNode } from "@opentui/solid";
import { insert as _$insert } from "@opentui/solid";
import { setProp as _$setProp } from "@opentui/solid";
import { use as _$use } from "@opentui/solid";
import { createElement as _$createElement } from "@opentui/solid";
import { For, Show, createEffect, createRoot, createSignal } from "solid-js";
import { homedir } from "node:os";
import { join } from "node:path";
import { Plugin } from "@opencode/plugin/tui";
import { deviceStats } from "./device-stats.js";
import { isOpenAI, line, openaiLogin, openaiStatus, weekly } from "./resets.js";

// Codex limit reset info from codex-resets.com and the weekly Codex usage of the
// OpenCode ChatGPT login, appended to the prompt footer. The OpenAI parts show and
// fetch only while the prompt's model is an OpenAI one; the device figures always show.
// It also hides OpenCode's session directory in the footer.
const API = "https://codex-resets.com/api/resets";
const DATABASE = join(process.env.XDG_DATA_HOME ?? join(homedir(), ".local/share"), "opencode/opencode.db");
const FETCH_MS = 10 * 60 * 1000;
const USAGE_MS = 5 * 60 * 1000;
const TICK_MS = 60 * 1000;
const DEVICE_MS = 15 * 1000;
// OpenCode's own footer text with the session directory; the plugin hides it to give the status room
const LOCATION_ID = "prompt.footer.location";
const HIDE_MS = 1000;
export default Plugin.define({
  id: "codex-resets",
  setup(context) {
    const [data, setData] = createSignal();
    const [now, setNow] = createSignal(Date.now());
    const [usage, setUsage] = createSignal();
    const [device, setDevice] = createSignal();
    let seen;
    const refresh = async () => {
      if (!isOpenAI(context.ui.model.current())) return;
      try {
        const res = await fetch(API, {
          signal: AbortSignal.timeout(10_000)
        });
        if (!res.ok) return;
        const next = await res.json();
        const key = next.scheduled?.tweet_id ?? next.events?.[0]?.tweet_id;
        if (seen !== undefined && key !== seen) {
          context.ui.toast.show({
            variant: "info",
            title: "Codex resets",
            message: line(next, Date.now()).text,
            duration: 10_000
          });
        }
        seen = key;
        setData(next);
      } catch {
        // network errors keep the last known data
      }
    };
    const refreshUsage = async () => {
      if (!isOpenAI(context.ui.model.current())) return;
      try {
        setUsage(await weekly(await openaiLogin(DATABASE, Date.now())));
      } catch {
        // a missing login or network error keeps the last known usage
      }
    };
    // the footer remounts with the prompt, so the location is hidden on every mount and on a tick
    const hideLocation = () => {
      const node = context.renderer.root.findDescendantById(LOCATION_ID);
      if (node?.visible) node.visible = false;
    };
    const refreshDevice = async () => {
      setDevice(await deviceStats(process.cwd()));
    };
    void refreshDevice();
    // the OpenAI data loads when the prompt's model becomes an OpenAI one
    const stopWatching = createRoot(dispose => {
      createEffect(() => {
        if (isOpenAI(context.ui.model.current())) void Promise.all([refresh(), refreshUsage()]);
      });
      return dispose;
    });
    const timers = [setInterval(refresh, FETCH_MS), setInterval(refreshUsage, USAGE_MS), setInterval(() => setNow(Date.now()), TICK_MS), setInterval(refreshDevice, DEVICE_MS), setInterval(hideLocation, HIDE_MS)];
    const status = () => openaiStatus(context.ui.model.current(), usage(), data(), now());
    const color = () => {
      const tone = status().reset.tone;
      return tone === "warn" ? context.theme.text.feedback.warning.base : tone === "ok" ? context.theme.text.feedback.success.base : context.theme.text.muted;
    };
    const unslot = context.ui.slot({
      append: "prompt.footer.status",
      // read the signals inside JSX expressions so the compiled effects track them
      // one line when the width allows; each group wraps whole, so a number never parts from its label
      render: () => (() => {
        var _el$ = _$createElement("box"),
          _el$2 = _$createElement("box"),
          _el$3 = _$createElement("text"),
          _el$4 = _$createElement("text");
        _$insertNode(_el$, _el$2);
        _$use(() => queueMicrotask(hideLocation), _el$);
        _$setProp(_el$, "flexGrow", 1);
        _$setProp(_el$, "flexDirection", "row");
        _$setProp(_el$, "flexWrap", "wrap");
        _$setProp(_el$, "justifyContent", "flex-end");
        _$setProp(_el$, "columnGap", 2);
        _$insertNode(_el$2, _el$3);
        _$insertNode(_el$2, _el$4);
        _$setProp(_el$2, "flexDirection", "row");
        _$setProp(_el$2, "gap", 2);
        _$insert(_el$3, () => status().usage);
        _$insert(_el$4, () => status().reset.text);
        _$insert(_el$, _$createComponent(Show, {
          get when() {
            return device();
          },
          children: stats => (() => {
            var _el$5 = _$createElement("box");
            _$setProp(_el$5, "flexDirection", "row");
            _$setProp(_el$5, "gap", 1);
            _$insert(_el$5, _$createComponent(For, {
              get each() {
                return stats().values;
              },
              children: value => (() => {
                var _el$6 = _$createElement("text");
                _$insert(_el$6, () => `${value.label} ${value.percent}%`);
                _$effect(_$p => _$setProp(_el$6, "fg", value.percent >= 90 ? context.theme.text.feedback.error.base : value.percent >= 70 ? context.theme.text.feedback.warning.base : context.theme.text.muted, _$p));
                return _el$6;
              })()
            }));
            return _el$5;
          })()
        }), null);
        _$effect(_p$ => {
          var _v$ = context.theme.text.muted,
            _v$2 = color();
          _v$ !== _p$.e && (_p$.e = _$setProp(_el$3, "fg", _v$, _p$.e));
          _v$2 !== _p$.t && (_p$.t = _$setProp(_el$4, "fg", _v$2, _p$.t));
          return _p$;
        }, {
          e: undefined,
          t: undefined
        });
        return _el$;
      })()
    });
    return () => {
      unslot();
      stopWatching();
      for (const timer of timers) clearInterval(timer);
    };
  }
});
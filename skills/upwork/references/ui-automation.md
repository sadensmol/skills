# Upwork UI automation: what works

Upwork's web app is a single-page app with animated, often unstable elements. The plain
"click the element" and "type into the field" actions often time out or have no effect.
Use these patterns from the start.

## Clicks

- **Timeout with "element is not stable" or "inert":** a dialog is still open, or the
  element keeps animating. Reload the page. Then click from the page itself:
  `locator.evaluate(b => b.click())`.
- **A JS click has no effect** (dropdown items, confirm popovers, some Save buttons):
  click with the mouse at the element's bounding box:
  `const b = await loc.boundingBox(); await page.mouse.click(b.x + b.width / 2, b.y + b.height / 2)`.
- **Confirm popovers** ("Are you sure you want to remove it?") have hidden copies in the
  DOM. Use the copy whose bounding box has a non-zero size.
- **A Save that will not fire:** take a snapshot, then `dispatchEvent('click')` on its
  ref. Reload and check that the value saved.

## Text input

- `fill()` works for plain inputs and textareas.
- **Typeahead fields** (skills, tags, time zone) ignore `keyboard.type` after a click.
  Focus them from the page (`e.focus()`), then use `keyboard.insertText(text)`. Press
  Space and then Backspace to trigger the search. Read the options from the element named
  by the input's `aria-controls`. Pick one with ArrowDown × (index + 1) and Enter, or with
  a mouse click on the option's bounding box.
- **Never press Backspace or Meta+A in an empty tag field:** Backspace deletes the last
  chip. To clear the text, use the native setter:
  `Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set.call(e, ''); e.dispatchEvent(new Event('input', { bubbles: true }))`.
- **Masked money fields** (`$0.00`): clear with the native setter, focus, use
  `insertText('23')`, then send `change` and blur. Typing into the old value gives
  `$1,023.00`. Read the field after blur.
- **Radio and checkbox:** click the `input` element from the page (`input.click()`),
  then read `checked`.
- The catalog search-tag field sometimes rejects every input. Tags are optional. Move on.

## File upload

The browser extension may block the native file chooser ("Not allowed"). Read the file,
encode it as base64, and set it on the hidden `input[type=file]`:

```js
async (page) => {
  await page.evaluate(async ([b64, name]) => {
    const bin = Uint8Array.from(atob(b64), c => c.charCodeAt(0));
    const inp = [...document.querySelectorAll('input[type=file]')].find(i => i.accept.includes('image/png'));
    const dt = new DataTransfer(); dt.items.add(new File([bin], name, { type: 'image/png' }));
    inp.files = dt.files;
    inp.dispatchEvent(new Event('change', { bubbles: true }));
  }, ['<base64>', 'cover.png']);
}
```

Gallery uploads then open a crop dialog. Click its *Upload* button for each image, one
image at a time. Then count the uploaded images: an image with no confirmed crop is
dropped without notice.

The tool echoes the whole script, base64 included. Large output is saved to a file:
read only the `### Result` line from it.

## Multi-step wizards (catalog project, consultation)

- After *Save & Continue*, the URL changes to the next `?step=`, but the page can still
  show the old step. Load the step URL again before you read or fill fields.
- The new project's id appears in the URL after the first save
  (`/nx/project-dashboard/<id>?step=…`). Keep it, and go to each step by URL.
- Fields with the same label repeat once per tier. Fill them by index: three tier titles,
  then three descriptions, three delivery-day fields, then three revision fields.
- Extras such as "Fast Delivery" may add work or cost. Leave them unchecked unless the
  user asks for them.

## Images

| Where | Minimum size |
|---|---|
| Portfolio | 400×300; 1000×750 recommended |
| Consultation gallery | 1000×750 |
| Catalog gallery | under 4000 px; 1000×750 is safe |

- Pad a small screenshot onto a canvas: `sips -Z 900 in.png`, then
  `sips -p 960 1280 --padColor 141414 in.png` (macOS).
- `sips -c` crops from the center and ignores `--cropOffset`. To crop the top of a page,
  take a new screenshot with a `clip` rectangle.
- **Cover images:** write a small HTML page (headline + 3–5 boxes with arrows), load it
  with `page.setContent(html)` at a 1280×960 viewport, and take a screenshot. Check that
  no box runs past the edge. Then reset the viewport.
- Look at every image before you upload it: no personal data, no link text, no
  third-party marks.

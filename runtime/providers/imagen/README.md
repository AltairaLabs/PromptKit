# Google image provider (`imagen`)

Generates images with Google's models over the Gemini API.

Google shut its Imagen models down on 2026-08-17. The provider keeps its type name and now uses the Gemini image models. The default is `gemini-nano-banana-2.1`, the successor Google names.

```yaml
id: images
role: image
type: imagen
model: gemini-nano-banana-2.1 # optional
```

Set `GEMINI_API_KEY` or `GOOGLE_API_KEY`, or name a key with `credential`.

| Model name | API method | Images per call | Cost |
|---|---|---|---|
| `gemini-*` | `:generateContent` | 1, so a count of 3 is three calls | tokens, from the response's usage, at the built-in prices or `pricing` in the config |
| `imagen-*` | `:predict` | up to 4 | a flat rate per image |

`imagen-*` names work only through a `base_url` that still serves them.

- **Size** is sent as the nearest aspect ratio the model takes. The output resolution is the model's own.
- **Count** is 1 to 4. When some of the calls fail, the images that were made are returned and the failure is logged.
- **Quality** is not sent. The model decides it.
- **Format** is the model's own, JPEG or PNG, and the response says which. When one request gets both, all its images become PNG.

It does not stream, and it does not edit existing images.

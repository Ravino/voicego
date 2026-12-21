# Third-party license texts for optional piper libraries

These are reference license texts for the prebuilt shared libraries the
**optional out-of-core** piper engine plugin bundles beside itself
(`<plugin dir>/lib/`): sherpa-onnx / ONNX Runtime. The core release no longer
ships piper or these libraries and `packaging/build_packages.sh` does not
stage this directory; the piper plugin's own per-user bundle/installer must
carry the matching license notices with the libraries it distributes.

| Bundled file(s) | Component | Version / source | License | Text |
|---|---|---|---|---|
| `libsherpa-onnx-c-api.so`, `libsherpa-onnx-cxx-api.so` | sherpa-onnx | `github.com/k2-fsa/sherpa-onnx-go-linux@v1.13.2` (module cache `LICENSE`, copied verbatim; upstream https://github.com/k2-fsa/sherpa-onnx) | Apache-2.0 | `sherpa-onnx-LICENSE.txt` |
| `libonnxruntime.so` | ONNX Runtime | Prebuilt library bundled in `sherpa-onnx-go-linux@v1.13.2` `lib/<arch>/`; upstream https://github.com/microsoft/onnxruntime | MIT | `onnxruntime-LICENSE.txt` |

`onnxruntime-LICENSE.txt` is the upstream MIT license text
(`https://raw.githubusercontent.com/microsoft/onnxruntime/main/LICENSE`,
retrieved 2026-12-20; copyright Microsoft Corporation).

When updating the sherpa-onnx module version, refresh `sherpa-onnx-LICENSE.txt`
from the new module `LICENSE` and re-check the bundled ONNX Runtime notice.

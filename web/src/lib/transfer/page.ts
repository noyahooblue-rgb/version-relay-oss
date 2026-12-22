// The transfer for the pages whose scripts are not bundled:
// web/static/upload.js calls window.VRC.createTransfer.
import { createTransfer } from "./index.ts";

const w = window as unknown as { VRC?: { createTransfer?: typeof createTransfer } };
(w.VRC ??= {}).createTransfer = createTransfer;

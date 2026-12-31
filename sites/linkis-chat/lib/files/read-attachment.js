/**
 * readAttachment(file, options) → { name, kind, text, cut, notes }
 *
 * The file stays in the visitor's browser. Only the words in it are handed over,
 * to become part of the question: signed, counted in tokens, reviewed and priced
 * like everything else the visitor writes.
 *
 * Throws AttachmentError, whose message can be shown as it is.
 *
 * options.limit    characters at most (18,000)
 * options.seconds  after which a file is given up (20)
 * options.pdfjs    () => import("pdfjs-dist"), loaded only for the first PDF
 * options.pdfAssets  where pdfjs-dist/cmaps/ and pdfjs-dist/build/pdf.worker.min.mjs are
 *                  served, with a slash at the end. Without the cmaps many Chinese,
 *                  Japanese and Korean PDFs have no text.
 */
import { AttachmentError, LIMITS, asPartOfQuestion, checkContent, finish, kindOf } from "./attachment-core.js";

export { AttachmentError, LIMITS, asPartOfQuestion };

const PDF_PAGES = 500;

let last = Promise.resolve();

/** One after another, so that twenty dropped files do not fill the memory. */
export function readAttachment(file, options = {}) {
  const mine = last.then(() => read(file, options));
  last = mine.catch(() => {});
  return mine;
}

async function read(file, { limit = LIMITS.chars, seconds = 20, pdfjs, pdfAssets = "/pdfjs/" } = {}) {
  const kind = kindOf(file.name);
  // Before anything is loaded into memory
  if (file.size > LIMITS.fileBytes) throw new AttachmentError("large", `The file is larger than ${LIMITS.fileBytes / 1e6} MB.`);
  const bytes = new Uint8Array(await file.arrayBuffer().catch(() => {
    throw new AttachmentError("gone", "The file could not be opened.");
  }));
  if (kind !== "pdf") return { name: file.name, ...(await inWorker(file.name, bytes, limit, seconds)) };
  checkContent(kind, bytes);
  if (!pdfjs) throw new AttachmentError("kind", "PDF files cannot be read yet.");
  return { name: file.name, kind, ...finish(await pdf(await pdfjs(), bytes, limit, seconds, pdfAssets), limit) };
}

const tooSlow = () => new AttachmentError("slow", "The file took too long to read. It was given up.");

function inWorker(name, bytes, limit, seconds) {
  return new Promise((resolve, reject) => {
    const worker = new Worker(new URL("./attachment-worker.js", import.meta.url), { type: "module" });
    const end = (settle, value) => {
      clearTimeout(timer);
      worker.terminate(); // whatever it is doing
      settle(value);
    };
    const timer = setTimeout(end, seconds * 1000, reject, tooSlow());
    worker.onmessage = ({ data }) =>
      data.done ? end(resolve, data.done) : end(reject, new AttachmentError(data.failed.code, data.failed.message));
    worker.onerror = () => end(reject, new AttachmentError("broken", "The file could not be read."));
    worker.postMessage({ name, bytes, limit }, [bytes.buffer]);
  });
}

/** Only the text of a PDF. Its scripts, links, forms, files and pictures are never touched, nothing is drawn. */
async function pdf(pdfjs, bytes, limit, seconds, assets) {
  pdfjs.GlobalWorkerOptions.workerSrc ||= `${assets}pdf.worker.min.mjs`;
  const task = pdfjs.getDocument({
    data: bytes,
    isEvalSupported: false, // for versions before 6, which could be made to run code (CVE-2024-4367)
    enableXfa: false,
    disableFontFace: true,
    useSystemFonts: false,
    useWorkerFetch: false,
    useWasm: false,
    stopAtErrors: false,
    verbosity: 0,
    cMapUrl: `${assets}cmaps/`,
    cMapPacked: true,
  });
  let timer;
  const late = new Promise((_, reject) => {
    timer = setTimeout(() => reject(tooSlow()), seconds * 1000);
  });
  try {
    return await Promise.race([late, pages(task, limit)]);
  } catch (problem) {
    if (problem instanceof AttachmentError) throw problem;
    if (problem?.name === "PasswordException") throw new AttachmentError("locked", "The PDF has a password.");
    throw new AttachmentError("broken", "The PDF could not be read.");
  } finally {
    clearTimeout(timer);
    task.destroy().catch(() => {}); // ends pdf.js's worker for this file too
  }
}

async function pages(task, limit) {
  const found = await task.promise;
  const parts = [];
  let length = 0, letters = 0, page = 0;
  while (page < Math.min(found.numPages, PDF_PAGES) && length <= limit * 1.2) {
    const { items } = await (await found.getPage(++page)).getTextContent();
    let text = "";
    for (const item of items) {
      if (typeof item.str !== "string") continue;
      text += item.str + (item.hasEOL ? "\n" : "");
      if (text.length > limit * 2) break;
    }
    letters += text.replace(/\s/g, "").length;
    parts.push(`[Page ${page}]\n${text}\n\n`);
    length += text.length + 12;
  }
  if (letters < page * 5) throw new AttachmentError("scan", "There is no text in this PDF, only pictures of it (a scan).");
  const cut = page < found.numPages;
  return { text: parts.join(""), cut, notes: cut ? [`Read up to page ${page} of ${found.numPages}.`] : [] };
}

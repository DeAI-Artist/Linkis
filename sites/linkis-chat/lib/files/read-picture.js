/**
 * readPicture(file, options) → { name, kind: "picture", url, width, height, bytes }
 * asChange(picture, words)   → the text to sign and send with the model "catgpt-image"
 *
 * Draws the visitor's photo anew in their own browser, small enough for the way to
 * the provider. That also leaves behind where it was taken and anything hidden in
 * the file. The gateway draws it anew once more and trusts nothing from here.
 *
 * Throws AttachmentError, whose message can be shown as it is.
 *
 * options.side   longest side in pixels (1536; ChatGPT does not look closer)
 * options.bytes  at most (600,000; the gateway takes 700,000, the entrance 1 MB of base64)
 */
import { AttachmentError } from "./attachment-core.js";

const FILE_BYTES = 15e6;
const SHORTEST = 16;

const starts = (head, ...bytes) => bytes.every((b, i) => b === null || head[i] === b);

function isPicture(head) {
  return starts(head, 0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a) || starts(head, 0xff, 0xd8, 0xff) ||
    starts(head, 0x52, 0x49, 0x46, 0x46, null, null, null, null, 0x57, 0x45, 0x42, 0x50);
}

export async function readPicture(file, { side = 1536, bytes = 600_000 } = {}) {
  if (file.size > FILE_BYTES) throw new AttachmentError("large", `The picture is larger than ${FILE_BYTES / 1e6} MB.`);
  const head = new Uint8Array(await file.slice(0, 12).arrayBuffer().catch(() => {
    throw new AttachmentError("gone", "The file could not be opened.");
  }));
  if (!isPicture(head)) throw new AttachmentError("kind", "Only PNG, JPEG and WebP pictures can be added.");
  const picture = await createImageBitmap(file).catch(() => {
    throw new AttachmentError("broken", "The picture could not be read.");
  });
  try {
    if (Math.min(picture.width, picture.height) < SHORTEST) throw new AttachmentError("small", "The picture is too small.");
    let scale = Math.min(1, side / Math.max(picture.width, picture.height));
    for (; ; scale *= 0.8) {
      const drawn = draw(picture, scale);
      // A clear background only survives as PNG, which has no quality to give up.
      for (const [type, quality] of drawn.clear ? [["image/png"]] : [0.9, 0.8, 0.7].map((q) => ["image/jpeg", q])) {
        const blob = await new Promise((done) => drawn.canvas.toBlob(done, type, quality));
        if (blob && blob.size <= bytes)
          return { name: file.name, kind: "picture", url: await asUrl(blob), width: drawn.canvas.width, height: drawn.canvas.height, bytes: blob.size };
      }
      if (scale * Math.max(picture.width, picture.height) < 200) throw new AttachmentError("large", "The picture could not be made small enough.");
    }
  } finally {
    picture.close();
  }
}

function draw(picture, scale) {
  const canvas = document.createElement("canvas");
  canvas.width = Math.max(SHORTEST, Math.round(picture.width * scale));
  canvas.height = Math.max(SHORTEST, Math.round(picture.height * scale));
  const pen = canvas.getContext("2d", { willReadFrequently: true });
  pen.imageSmoothingQuality = "high";
  pen.drawImage(picture, 0, 0, canvas.width, canvas.height);
  const { data } = pen.getImageData(0, 0, canvas.width, canvas.height);
  let clear = false;
  for (let i = 3; i < data.length && !clear; i += 4) clear = data[i] < 255;
  return { canvas, clear };
}

function asUrl(blob) {
  return new Promise((done, failed) => {
    const reader = new FileReader();
    reader.onload = () => done(reader.result);
    reader.onerror = () => failed(new AttachmentError("broken", "The picture could not be read."));
    reader.readAsDataURL(blob);
  });
}

/** The name is only for people who read the text; what could end the Markdown is left out of it. */
export function asChange(picture, words) {
  const name = picture.name.replace(/[^\p{L}\p{N}. _-]/gu, "").slice(0, 60);
  return `![${name}](${picture.url})\n\n${words.trim()}`;
}

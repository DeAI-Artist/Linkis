/**
 * Turns a file into words. Nothing in the file is run, shown or followed, and no
 * more is unpacked than the limits below allow, whatever the file claims.
 *
 * Pure functions without DOM or network: they run in a Worker (attachment-worker.js)
 * and in Node (test/). PDF is not here, see read-attachment.js.
 */

export const LIMITS = {
  fileBytes: 10_000_000, // the file as it is
  unpackedBytes: 40_000_000, // everything unpacked from it, counted while unpacking
  entries: 3_000, // files in a .docx, .xlsx or .pptx
  sheets: 50,
  columns: 256,
  chars: 18_000, // of text handed over
};

// The same kinds of text the site takes today
const TEXT = /\.(txt|md|markdown|csv|tsv|json|ya?ml|xml|html?|css|[cm]?[jt]sx?|py|rb|go|rs|java|kt|swift|[ch]|cc|cpp|hpp|cs|php|sh|sql|sol|toml|ini|log|tex|r|m)$/i;
const OFFICE = { docx: "word/", xlsx: "xl/", pptx: "ppt/" };

export class AttachmentError extends Error {
  /** code: for the program; message: for the person, in English like the rest of the site */
  constructor(code, message) {
    super(message);
    this.name = "AttachmentError";
    this.code = code;
  }
}
const refuse = (code, message) => {
  throw new AttachmentError(code, message);
};

/** What the name says it is: "text", "docx", "xlsx", "pptx" or "pdf". Throws for everything else. */
export function kindOf(name) {
  const end = (/\.([a-z0-9]+)$/i.exec(name) ?? [, ""])[1].toLowerCase();
  if (end === "pdf" || end in OFFICE) return end;
  if (TEXT.test(name)) return "text";
  if (/^(doc|xls|ppt)$/.test(end)) refuse("old", `Old Office files cannot be read. Save it as .${end}x first.`);
  if (/^(doc|xls|ppt)m$/.test(end)) refuse("macros", `Files with macros are not taken. Save it as .${end.slice(0, 3)}x first.`);
  if (/^(png|jpe?g|gif|webp|bmp|heic|heif|avif|tiff?|svg)$/.test(end)) refuse("picture", "Pictures cannot be read yet.");
  return refuse("kind", "Only text, PDF, Word, Excel and PowerPoint files can be added.");
}

const starts = (bytes, ...magic) => magic.every((value, i) => bytes[i] === value);

/** Throws if the content is not what the name says. */
export function checkContent(kind, bytes) {
  if (!bytes.length) refuse("empty", "The file is empty.");
  if (bytes.length > LIMITS.fileBytes) refuse("large", `The file is larger than ${LIMITS.fileBytes / 1e6} MB.`);
  const wrong = () => refuse("content", "The content of the file is not what its name says.");
  if (kind in OFFICE) {
    if (starts(bytes, 0xd0, 0xcf, 0x11, 0xe0)) refuse("locked", "The file has a password or is an old Office file.");
    if (!starts(bytes, 0x50, 0x4b, 3, 4)) wrong();
  } else if (kind === "pdf") {
    if (!starts(bytes, 0x25, 0x50, 0x44, 0x46, 0x2d)) wrong(); // %PDF- at the very start, no other file before it
  } else if (
    starts(bytes, 0x4d, 0x5a, 0x90) || starts(bytes, 0x7f, 0x45, 0x4c, 0x46) || starts(bytes, 0x50, 0x4b, 3, 4) ||
    starts(bytes, 0x25, 0x50, 0x44, 0x46, 0x2d) || starts(bytes, 0xd0, 0xcf, 0x11, 0xe0) || starts(bytes, 0x1f, 0x8b)
  ) wrong();
}

/** Text as UTF-8, UTF-16 with its mark, or GB18030, which Excel writes in China. */
export function decode(bytes) {
  const read = (encoding) => new TextDecoder(encoding, { fatal: true }).decode(bytes);
  if (starts(bytes, 0xff, 0xfe) || starts(bytes, 0xfe, 0xff)) {
    try { return read(bytes[0] === 0xff ? "utf-16le" : "utf-16be"); } catch { /* no text */ }
  } else if (!bytes.includes(0)) {
    try { return read("utf-8"); } catch { /* not UTF-8 */ }
    try { return read("gb18030"); } catch { /* no text either */ }
  }
  return refuse("binary", "This is not a text file.");
}

// PDFs printed by Chrome have the radical ⻓ where the letter 长 was meant. They look the same and are not.
const RADICALS = new Map("⻓长⻔门⻋车⻅见⻆角⻉贝⻘青⻚页⻛风⻜飞⻝食⻢马⻣骨⻤鬼⻥鱼⻦鸟⻨麦⻩黄⻬齐⻰龙⻳龟⺠民⻄西⻁虎⻙韦⻑長⻒镸⻮齿⻧卤⻪黾".match(/../gu).map((pair) => [...pair]));

/**
 * Takes out what a person does not see but a model reads: control characters,
 * marks that turn the direction of the text, invisible letters. They are how
 * instructions are hidden in a harmless looking file.
 */
export function clean(text) {
  return text
    .replace(/\r\n?|[\u2028\u2029\u0085]/g, "\n")
    .replace(/[\u2e80-\u2fdf]/g, (radical) => RADICALS.get(radical) ?? radical.normalize("NFKC"))
    .replace(/\u{1f3f4}[\u{e0020}-\u{e007e}]{1,8}\u{e007f}/gu, (flag) => flag.replace(/[\u{e0020}-\u{e007f}]/gu, (c) => String.fromCodePoint(c.codePointAt(0) - 0xe0000 + 0xf0000))) // the flags of England, Scotland and Wales, kept aside
    .replace(/[\u0000-\u0008\u000b\u000c\u000e-\u001f\u007f-\u009f\u00ad\u061c\u180e\u200b\u200e\u200f\u202a-\u202e\u2060-\u206f\ufeff\ufff0-\ufffb]|[\u{e0000}-\u{e0fff}]/gu, "")
    .replace(/\u{1f3f4}[\u{f0020}-\u{f007f}]+/gu, (flag) => flag.replace(/[\u{f0020}-\u{f007f}]/gu, (c) => String.fromCodePoint(c.codePointAt(0) - 0xf0000 + 0xe0000)))
    .toWellFormed()
    .split("\n").map((line) => line.trimEnd()).join("\n") // not by a pattern: that takes hours on a line made of blanks
    .replace(/\n{4,}/g, "\n\n\n")
    .trim();
}

// ── ZIP ──────────────────────────────────────────────────────

class Zip {
  constructor(bytes) {
    this.bytes = bytes;
    this.view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
    this.left = LIMITS.unpackedBytes;
    this.entries = new Map();
    const broken = () => refuse("broken", "The file is damaged.");
    let end = bytes.length - 22;
    const first = Math.max(0, end - 65_535);
    while (end >= first && this.view.getUint32(end, true) !== 0x06054b50) end--;
    if (end < first) broken();
    const count = this.view.getUint16(end + 10, true);
    let at = this.view.getUint32(end + 16, true);
    if (count > LIMITS.entries) refuse("large", "The file has too many parts.");
    for (let i = 0; i < count; i++) {
      if (at + 46 > end || this.view.getUint32(at, true) !== 0x02014b50) broken();
      const [names, extra, comment] = [28, 30, 32].map((offset) => this.view.getUint16(at + offset, true));
      const name = new TextDecoder().decode(bytes.subarray(at + 46, at + 46 + names));
      if (this.view.getUint16(at + 8, true) & 1) refuse("locked", "The file has a password.");
      if (this.entries.has(name)) broken(); // two of one name: programs disagree which one counts
      this.entries.set(name, {
        method: this.view.getUint16(at + 10, true),
        packed: this.view.getUint32(at + 20, true),
        start: this.view.getUint32(at + 42, true),
      });
      at += 46 + names + extra + comment;
    }
  }

  has(name) {
    return this.entries.has(name);
  }

  /** One part as text, or null if it is not there. Stops as soon as too much comes out. */
  async read(name) {
    const entry = this.entries.get(name);
    if (!entry) return null;
    const broken = () => refuse("broken", "The file is damaged.");
    if (entry.start + 30 > this.bytes.length || this.view.getUint32(entry.start, true) !== 0x04034b50) broken();
    const from = entry.start + 30 + this.view.getUint16(entry.start + 26, true) + this.view.getUint16(entry.start + 28, true);
    const packed = this.bytes.subarray(from, from + entry.packed);
    if (packed.length !== entry.packed) broken();
    if (entry.method === 0) {
      this.#take(packed.length);
      return new TextDecoder().decode(packed);
    }
    if (entry.method !== 8) broken();
    const reader = new Blob([packed]).stream().pipeThrough(new DecompressionStream("deflate-raw")).getReader();
    const decoder = new TextDecoder();
    const parts = [];
    try {
      for (;;) {
        const { done, value } = await reader.read();
        if (done) break;
        this.#take(value.length);
        parts.push(decoder.decode(value, { stream: true }));
      }
    } catch (problem) {
      reader.cancel().catch(() => {});
      if (problem instanceof AttachmentError) throw problem;
      broken();
    }
    return parts.join("") + decoder.decode();
  }

  #take(bytes) {
    this.left -= bytes;
    if (this.left < 0) refuse("large", "The file unpacks to far more than its size. It was not read.");
  }
}

// ── XML ──────────────────────────────────────────────────────

const ENTITIES = { amp: "&", lt: "<", gt: ">", quot: '"', apos: "'" };
const plain = (text) =>
  text.includes("&")
    ? text.replace(/&(?:#(\d{1,7})|#x([0-9a-f]{1,6})|(amp|lt|gt|quot|apos));/gi, (all, dec, hex, name) => {
        if (name) return ENTITIES[name.toLowerCase()];
        const code = dec ? parseInt(dec, 10) : parseInt(hex, 16);
        return code <= 0x10ffff && !(code >= 0xd800 && code <= 0xdfff) ? String.fromCodePoint(code) : "";
      })
    : text;

const ATTRIBUTES = new Map();
const local = (name) => (name.startsWith("x:") ? name.slice(2) : name); // some programs write <x:row> for <row>

/**
 * Walks through XML once, from front to back: on.open(name, attribute),
 * on.close(name), on.text(text). on.open or on.close may return true to stop.
 * Office never writes a DOCTYPE, and entities are declared nowhere else.
 */
function walk(xml, on) {
  if (/<!(DOCTYPE|ENTITY)/i.test(xml)) refuse("content", "The file contains something no Office program writes.");
  let at = 0;
  while (at < xml.length) {
    const open = xml.indexOf("<", at);
    if (open < 0) break;
    if (open > at) on.text?.(plain(xml.slice(at, open)));
    if (xml.startsWith("<!--", open)) {
      const end = xml.indexOf("-->", open);
      if (end < 0) break;
      at = end + 3;
      continue;
    }
    if (xml.startsWith("<![CDATA[", open)) {
      const end = xml.indexOf("]]>", open);
      if (end < 0) break;
      on.text?.(xml.slice(open + 9, end));
      at = end + 3;
      continue;
    }
    const end = xml.indexOf(">", open);
    if (end < 0) break;
    at = end + 1;
    const tag = xml.slice(open + 1, end);
    if (tag[0] === "?" || tag[0] === "!") continue;
    if (tag[0] === "/") {
      if (on.close?.(local(tag.slice(1).trim()))) return;
      continue;
    }
    const alone = tag.endsWith("/");
    const name = local(/^[^\s/]*/.exec(tag)[0]);
    const attribute = (wanted) => {
      if (!ATTRIBUTES.has(wanted)) ATTRIBUTES.set(wanted, new RegExp(`\\s${wanted}\\s*=\\s*(?:"([^"]*)"|'([^']*)')`));
      const found = ATTRIBUTES.get(wanted).exec(tag);
      return found ? plain(found[1] ?? found[2]) : undefined;
    };
    if (on.open?.(name, attribute, alone)) return;
    if (alone && on.close?.(name)) return;
  }
}

/** Collects text, and says when there is enough of it. */
class Words {
  constructor(limit) {
    this.limit = limit;
    this.parts = [];
    this.length = 0;
  }
  add(text) {
    this.parts.push(text);
    this.length += text.length;
    return this.full;
  }
  get full() {
    return this.length > this.limit;
  }
  toString() {
    return this.parts.join("");
  }
}

/** rId → path inside the file. Links to anywhere outside are left out. */
async function targets(zip, folder, part) {
  const found = new Map();
  const xml = await zip.read(`${folder}_rels/${part}.rels`);
  if (xml) {
    walk(xml, {
      open(name, attribute) {
        if (name !== "Relationship" || attribute("TargetMode") === "External") return;
        const target = attribute("Target") ?? "";
        const path = target.startsWith("/") ? target.slice(1) : folder + target;
        if (!path.includes("..")) found.set(attribute("Id"), path);
      },
    });
  }
  return found;
}

// ── Word ─────────────────────────────────────────────────────

async function docx(zip, limit) {
  const xml = (await zip.read("word/document.xml")) ?? refuse("broken", "The file is damaged.");
  const words = new Words(limit);
  let inText = false, inRun = false, skip = 0, tables = 0, line = "", hidden = false, onlyHidden = false, sawHidden = false, prefix = "";
  const flush = () => {
    if (line.trim() || !onlyHidden) words.add(prefix + line + "\n");
    line = prefix = "";
    onlyHidden = false;
    return words.full;
  };
  walk(xml, {
    open(name, attribute, alone) {
      if (name === "mc:Fallback" && !alone) skip++; // the same text box a second time, for old programs
      if (skip) return false;
      if (name === "w:tbl") tables++;
      else if (name === "w:t") inText = !alone;
      else if (name === "w:tab") line += inRun ? "\t" : ""; // outside of a run it is the place of a tab stop
      else if (name === "w:br" || name === "w:cr") line += tables ? " " : "\n";
      else if (name === "w:r") {
        inRun = !alone;
        hidden = false;
      }
      else if (name === "w:vanish") hidden = !/^(0|false|off)$/.test(attribute("w:val") ?? "");
      else if (name === "w:pStyle" && !tables) {
        const level = /^heading\s?([1-6])$/i.exec(attribute("w:val") ?? "")?.[1];
        if (level) prefix = "#".repeat(level) + " ";
      } else if (name === "w:numPr" && !tables && !prefix) prefix = "- ";
      return false;
    },
    text(text) {
      if (!inText || skip) return;
      if (hidden) sawHidden = onlyHidden = true;
      else line += text;
    },
    close(name) {
      if (name === "mc:Fallback") skip--;
      if (skip) return false;
      if (name === "w:t") inText = false;
      else if (name === "w:r") inRun = false;
      else if (name === "w:tbl") tables--;
      else if (name === "w:p") {
        if (tables) line += " ";
        else return flush();
      } else if (name === "w:tc") line = line.trimEnd() + " | ";
      else if (name === "w:tr") {
        line = line.replace(/ \| $/, "");
        return flush();
      }
      return false;
    },
  });
  if (line.trim()) flush();
  return { text: String(words), cut: words.full, notes: sawHidden ? ["Hidden text was left out."] : [] };
}

// ── PowerPoint ───────────────────────────────────────────────

async function pptx(zip, limit) {
  const xml = (await zip.read("ppt/presentation.xml")) ?? refuse("broken", "The file is damaged.");
  const paths = await targets(zip, "ppt/", "presentation.xml");
  const order = [];
  walk(xml, { open: (name, attribute) => void (name === "p:sldId" && order.push(paths.get(attribute("r:id")))) });
  const words = new Words(limit);
  let hidden = 0, read = 0;
  for (const [index, path] of order.entries()) {
    if (words.full) break;
    const slide = path && (await zip.read(path));
    if (!slide) continue;
    let inText = false, line = "", show = true, skip = 0;
    const lines = [];
    walk(slide, {
      open(name, attribute, alone) {
        if (name === "p:sld" && /^(0|false)$/.test(attribute("show") ?? "")) show = false;
        else if (name === "mc:Fallback" && !alone) skip++;
        else if (name === "a:t") inText = !alone;
        else if (name === "a:br") line += "\n";
        return !show;
      },
      text: (text) => void (inText && !skip && (line += text)),
      close(name) {
        if (name === "mc:Fallback") skip--;
        else if (name === "a:t") inText = false;
        else if (name === "a:p") {
          if (line.trim()) lines.push(line.trim());
          line = "";
        }
        return false;
      },
    });
    if (!show) hidden++;
    else {
      read++;
      words.add(`[Slide ${index + 1}]\n${lines.join("\n")}\n\n`);
    }
  }
  const notes = hidden ? [`${hidden} hidden slide(s) were left out.`] : [];
  if (words.full) notes.push(`Read up to slide ${read + hidden} of ${order.length}.`);
  return { text: String(words), cut: words.full, notes };
}

// ── Excel ────────────────────────────────────────────────────

const BUILT_IN = new Map([[9, "percent"], [10, "percent"], [46, "hours"]]);
for (const [from, to] of [[14, 22], [27, 36], [45, 45], [47, 47], [50, 58]]) for (let id = from; id <= to; id++) BUILT_IN.set(id, "date");

function lookOf(format) {
  const code = format.replace(/"[^"]*"|\\./g, "");
  if (/\[(h+|m+|s+)\]/i.test(code)) return "hours"; // more than a day of them, such as 36:30
  const rest = code.replace(/\[[^\]]*\]/g, "");
  return /[ymdhs]/i.test(rest) && !/general/i.test(rest) ? "date" : rest.includes("%") ? "percent" : "";
}

/** "date", "hours", "percent" or "" for every cell style */
async function styles(zip) {
  const xml = await zip.read("xl/styles.xml");
  const formats = new Map(), looks = [];
  let inside = false;
  if (xml) {
    walk(xml, {
      open(name, attribute, alone) {
        if (name === "numFmt") formats.set(Number(attribute("numFmtId")), lookOf(attribute("formatCode") ?? ""));
        else if (name === "cellXfs") inside = !alone;
        else if (name === "xf" && inside) {
          const id = Number(attribute("numFmtId") ?? 0);
          looks.push(formats.get(id) ?? BUILT_IN.get(id) ?? "");
        }
        return false;
      },
      close: (name) => name === "cellXfs",
    });
  }
  return looks;
}

/** The day Excel means by a number */
function day(serial, from1904) {
  const time = Math.round((serial + (from1904 ? 1462 : serial < 60 ? 1 : 0)) * 86_400) * 1000 + Date.UTC(1899, 11, 30);
  if (!Number.isFinite(time) || serial < 0 || serial > 2_958_466) return null;
  const said = new Date(time).toISOString();
  if (serial < 1 && !from1904) return said.slice(11, 19); // only a time
  return said.endsWith("T00:00:00.000Z") ? said.slice(0, 10) : `${said.slice(0, 10)} ${said.slice(11, 19)}`;
}

function hours(days) {
  const seconds = Math.round(days * 86_400);
  const two = (number) => String(number).padStart(2, "0");
  return `${Math.trunc(seconds / 3600)}:${two(Math.trunc(Math.abs(seconds) / 60) % 60)}:${two(Math.abs(seconds) % 60)}`;
}

const column = (reference) => {
  let number = 0;
  for (const letter of /^[A-Z]{1,3}/.exec(reference ?? "")?.[0] ?? "") number = number * 26 + letter.charCodeAt(0) - 64;
  return number - 1;
};
const csv = (value) => (/[",\n]/.test(value) ? `"${value.replaceAll('"', '""')}"` : value);

async function xlsx(zip, limit) {
  const book = (await zip.read("xl/workbook.xml")) ?? refuse("broken", "The file is damaged.");
  const paths = await targets(zip, "xl/", "workbook.xml");
  const sheets = [];
  let from1904 = false;
  walk(book, {
    open(name, attribute) {
      if (name === "workbookPr") from1904 = /^(1|true)$/.test(attribute("date1904") ?? "");
      if (name === "sheet") sheets.push({ name: attribute("name") ?? "", path: paths.get(attribute("r:id")), hidden: /hidden/i.test(attribute("state") ?? "") });
      return false;
    },
  });
  const shared = [];
  const strings = await zip.read("xl/sharedStrings.xml");
  if (strings) {
    let inText = false, reading = false, text = "";
    walk(strings, {
      open(name, _, alone) {
        if (name === "si") text = "";
        else if (name === "rPh") reading = !alone; // how a Japanese word is pronounced
        else if (name === "t") inText = !alone;
        return false;
      },
      text: (more) => void (inText && !reading && (text += more)),
      close(name) {
        if (name === "t") inText = false;
        else if (name === "rPh") reading = false;
        else if (name === "si") shared.push(text);
        return false;
      },
    });
  }
  const looks = await styles(zip);
  const words = new Words(limit);
  let wide = false, unsaved = 0, last = "";
  const visible = sheets.filter((sheet) => !sheet.hidden).slice(0, LIMITS.sheets);
  for (const sheet of visible) {
    if (words.full) break;
    const xml = sheet.path && (await zip.read(sheet.path));
    if (!xml) continue;
    last = sheet.name;
    words.add(`[Sheet: ${sheet.name}]\n`);
    let row = [], cell = null, inValue = false, formula = false, next = 0;
    walk(xml, {
      open(name, attribute, alone) {
        if (name === "row") { row = []; next = 0; }
        else if (name === "c") {
          const at = column(attribute("r"));
          cell = { at: at < 0 ? next : at, type: attribute("t") ?? "n", look: looks[Number(attribute("s") ?? -1)] ?? "", value: "" };
          next = cell.at + 1;
          formula = false;
        } else if (name === "f") formula = true;
        else if (name === "v" || name === "t") inValue = !alone;
        return false;
      },
      text: (text) => void (inValue && cell && (cell.value += text)),
      close(name) {
        if (name === "v" || name === "t") inValue = false;
        else if (name === "c" && cell) {
          let { value } = cell;
          const { at, type, look } = cell;
          if (type === "s") value = shared[Number(value)] ?? "";
          else if (type === "b") value = value === "1" ? "TRUE" : "FALSE";
          else if (type === "n" && value !== "") {
            const number = Number(value);
            if (look === "date") value = day(number, from1904) ?? value;
            else if (look === "hours") value = hours(number);
            else if (look === "percent") value = `${Number((number * 100).toPrecision(12))}%`;
            else if (Number.isFinite(number)) value = String(Number(number.toPrecision(15))); // 0.1 + 0.2 as Excel shows it
          }
          if (value === "" && formula) unsaved++;
          if (at >= LIMITS.columns) wide ||= value !== "";
          else if (value !== "") row[at] = value;
          cell = null;
        } else if (name === "row" && row.length) {
          return words.add(Array.from(row, (value) => csv(value ?? "")).join(",") + "\n");
        } else if (name === "sheetData") return true;
        return false;
      },
    });
    words.add("\n");
  }
  const notes = [];
  const hidden = sheets.filter((sheet) => sheet.hidden).length;
  if (hidden) notes.push(`${hidden} hidden sheet(s) were left out.`);
  if (sheets.length - hidden > LIMITS.sheets) notes.push(`Only the first ${LIMITS.sheets} sheets were read.`);
  if (wide) notes.push(`Only the first ${LIMITS.columns} columns were read.`);
  if (unsaved) notes.push(`${unsaved} formula(s) have no saved result.`);
  if (words.full) notes.push(`Read up to sheet "${last}", not to its end.`);
  return { text: String(words), cut: words.full, notes };
}

// ── All together ─────────────────────────────────────────────

/** {text, cut, notes}, cleaned and no longer than `limit` characters */
export function finish({ text, cut, notes }, limit = LIMITS.chars) {
  let words = clean(text);
  if (!words) refuse("empty", "There is no text in this file.");
  if (words.length > limit) {
    words = words.slice(0, limit).toWellFormed().replace(/\ufffd$/, "");
    const end = words.lastIndexOf("\n");
    if (end > limit * 0.8) words = words.slice(0, end); // no half line, which would be a wrong number in a table
    cut = true;
    notes = notes.filter((note) => !note.startsWith("Read up to")); // was read further than it is used
  }
  return { text: words, cut, notes: cut ? [...notes, `The file is long: only its first ${words.length.toLocaleString("en")} characters are used.`] : notes };
}

/** Text of a text or Office file. */
export async function extract(name, bytes, limit = LIMITS.chars) {
  const kind = kindOf(name);
  checkContent(kind, bytes);
  if (kind === "text") return { kind, ...finish({ text: decode(bytes), cut: false, notes: [] }, limit) };
  const zip = new Zip(bytes);
  const folder = OFFICE[kind];
  const types = (await zip.read("[Content_Types].xml")) ?? "";
  if (/macroEnabled|vbaProject/i.test(types) || zip.has(`${folder}vbaProject.bin`)) refuse("macros", "Files with macros are not taken.");
  if (![...zip.entries.keys()].some((entry) => entry.startsWith(folder))) refuse("content", "The content of the file is not what its name says.");
  // A little more than asked for, as cleaning takes some away
  return { kind, ...finish(await { docx, xlsx, pptx }[kind](zip, limit * 1.2 + 200), limit) };
}

/** How a file goes into the question. Nothing in it can end the block it stands in. */
export function asPartOfQuestion({ name, text, notes = [] }) {
  const longest = Math.max(2, ...Array.from(text.matchAll(/`+/g), (run) => run[0].length));
  const fence = "`".repeat(longest + 1);
  const safeName = clean(name).replace(/[\n`]/g, " ").slice(-80);
  return `File: ${safeName}\n${notes.length ? `(${notes.join(" ")})\n` : ""}${fence}\n${text}\n${fence}`;
}

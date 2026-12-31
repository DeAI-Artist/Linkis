/**
 * Turns a code block of an answer into a file, in the browser of the person who asked.
 * No file crosses the network: the answer has its content as text, and the chain has
 * already counted that text as tokens written.
 *
 *     ```csv title="budget.xlsx"        CSV becomes an Excel file
 *     ```markdown title="report.docx"   Markdown becomes a Word file
 *     ```markdown title="report.pdf"    … or a PDF, see pdf.js
 *     ```markdown title="talk.pptx"     … or PowerPoint slides, see slides.js
 *     ```python title="chart.png"       a script that makes the file is run, away from this page: see python.js
 *     ```python title="main.py"         everything else is saved as it is
 *
 * An answer can be steered by what is in an attachment, so names, formulas and links
 * are not trusted. Only save() needs a browser; the rest also runs in Node (test/).
 */

const LIMITS = { chars: 400_000, cells: 200_000, columns: 256, name: 100 };

// Kinds that a system runs, installs or opens with a program that does as the file says. They get .txt at
// their end. Source code that is often asked for (js, py, sh, ps1 …) is not among them.
const RISKY = new Set((
  "exe com scr pif msi msp mst msu msix msixbundle appx appxbundle appinstaller application appref-ms bat cmd btm vb vbs vbe vbp jse wsf wsh wsc ws hta htc cpl dll ocx sys drv " +
  "reg inf ins isp lnk url website scf shb shs sct chm hlp its msc gadget diagcab diagpkg theme themepack job crt cer der pfx p12 ade adp mad maf mag mam maq mar mas mat mau mav maw mda mdb mde mdt mdw mdz " +
  "accda accdb accde accdr docm dotm dot xlsm xltm xlam xla xll xlm xlw xlsb pptm potm ppam ppsm ppa sldm slk iqy oqy rqy dqy odc wiz one onepkg pub rdp rdg udl prf pst ost osd ops plg prg pcd fxp bas bgi " +
  "ps1xml ps2 ps2xml psc1 psc2 psd1 psdm1 psm1 msh msh1 msh2 mshxml cdxml jar jnlp class pyc pyo pyw pyz pyzw pth settingcontent-ms library-ms search-ms searchconnector-ms appcontent-ms contact " +
  "app command tool action workflow scpt scptd applescript osax pkg mpkg dmg webloc inetloc fileloc terminal prefpane mobileconfig provisionprofile kext bundle plugin saver qtz " +
  "desktop run appimage deb rpm snap flatpak flatpakref service apk aab ipa xapk crx xpi oex wgt iso img vhd vhdx vmdk cab air ksh csh fish asp aspx asx cnt grp hpj mht mhtml xbap xnk swf jsp"
).split(" "));
// Kinds that are not text. A script can make them (see python.js), words alone cannot.
const BINARY = new Set((
  "png jpg jpeg gif webp bmp ico icns tif tiff heic avif psd ai eps mp3 wav ogg oga opus flac m4a aac aif aiff mid midi mp4 m4v mov avi mkv webm zip rar 7z gz tgz bz2 xz tar zst epub mobi azw3 " +
  "ttf otf woff woff2 sqlite sqlite3 db parquet feather avro npy npz pkl h5 hdf5 mat rds bin dat stl 3mf glb blend dwg xlsx docx pptx pdf"
).split(" "));
const LANGUAGES = new Set("txt md csv tsv json jsonl yaml toml ini xml html css scss less svg js jsx ts tsx vue svelte py rb go rs java kt swift c h cpp cs php pl lua r m jl scala dart sh sql sol tex diff patch graphql proto cmake mmd po rst adoc ics vcf srt vtt".split(" "));
const BARE = /^(dockerfile|makefile|license|readme|gemfile|procfile)$/i;
const EXTENSIONS = {
  python: "py", javascript: "js", typescript: "ts", bash: "sh", shell: "sh", zsh: "sh", powershell: "ps1", markdown: "md", yaml: "yml",
  "c++": "cpp", csharp: "cs", "c#": "cs", ruby: "rb", rust: "rs", golang: "go", kotlin: "kt", latex: "tex", text: "txt", plaintext: "txt",
  solidity: "sol", mermaid: "mmd", perl: "pl", julia: "jl",
};
const INVISIBLE = /[\u0000-\u001f\u007f-\u009f\u00ad\u061c\u180e\u200b-\u200f\u2028-\u202e\u2060-\u206f\ufeff\ufff0-\uffff]|[\u{e0000}-\u{e0fff}]/gu;

/** What stands behind the ``` of a code block: `title="a b.csv"`, `title=a.csv` or `filename=…`. "" if there is no name. */
export function titleOf(meta) {
  const found = /(?:^|\s)(?:title|filename|file|name)=(?:"([^"]{1,300})"|'([^']{1,300})'|(\S{1,300}))/i.exec(String(meta ?? "").slice(0, 1000));
  return found ? found[1] ?? found[2] ?? found[3] : "";
}

/** A name that says what the file is and cannot do harm, and what has to be made of the text. */
export function plan(title, language = "") {
  const lang = String(language).toLowerCase();
  const usual = EXTENSIONS[lang] ?? (LANGUAGES.has(lang) ? lang : "txt");
  let name = String(title ?? "").normalize("NFC").replace(INVISIBLE, "").split(/[\\/]/).pop()
    .replace(/[<>:"|?*%]/g, "_").replace(/^[\s.]+/, "").replace(/[\s.]+$/, "");
  if (!name) name = `answer.${usual}`;
  let dot = name.lastIndexOf(".");
  let end = dot > 0 ? name.slice(dot + 1).toLowerCase() : "", stem = dot > 0 ? name.slice(0, dot) : name;
  const notes = [];
  let make = "text";
  if (/^(python|py)$/.test(lang) && !/^(|py|pyi|ipynb|txt|md)$/.test(end) && !RISKY.has(end)) {
    make = "python"; // a script under the name of another file: it makes that file
  } else if (end === "pdf") {
    make = "pdf";
  } else if (/^(pptx?|odp)$/.test(end)) {
    if (!/^pptx?$/.test(end)) notes.push(`A .${end} file cannot be made here, so this is a PowerPoint file.`);
    [make, end] = ["pptx", "pptx"];
  } else if (/^(docx?|odt|rtf|pages)$/.test(end)) {
    if (!/^docx?$/.test(end)) notes.push(`A .${end} file cannot be made here, so this is a Word file.`);
    [make, end] = ["docx", "docx"];
  } else if (/^(xlsx?|ods|numbers)$/.test(end)) {
    if (!/^xlsx?$/.test(end)) notes.push(`A .${end} file cannot be made here, so this is an Excel file.`);
    [make, end] = ["xlsx", "xlsx"];
  } else if (end === "csv" || end === "tsv") {
    make = end;
  } else if (RISKY.has(end) || BINARY.has(end) || !/^[a-z][a-z0-9_+-]{0,15}$/.test(end)) {
    if (end || !BARE.test(stem)) {
      if (end) {
        stem = name;
        notes.push(BINARY.has(end) ? `The answer has only words for this .${end} file, so they are saved as .txt.` : `.${end.slice(0, 20)} files can run or open other programs, so .txt was added to the name.`);
      }
      end = "txt";
    }
  }
  if (/^(con|prn|aux|nul|com\d|lpt\d|conin\$|conout\$)(\.|$)/i.test(stem)) stem = `_${stem}`;
  stem = [...stem].slice(0, LIMITS.name).join("").replace(/[\s.]+$/, "") || "answer";
  return { name: end ? `${stem}.${end}` : stem, make, notes };
}

/** { name, bytes, notes }: the file. `notes` are for the person. Throws an Error with a message for the person. */
export async function build({ title, language, text }) {
  const { name, make, notes } = plan(title, language);
  text = String(text ?? "").replace(/\r\n?/g, "\n").toWellFormed();
  if (text.length > LIMITS.chars) throw new Error("This is too long for a file.");
  if (!text.trim()) throw new Error("There is nothing in this file.");
  const encode = (words) => new TextEncoder().encode(words), stem = name.replace(/\.\w+$/, "");
  if (make === "python") return { name, notes, bytes: await (await import("./python")).run(text, name) }; // only in a browser
  if (make === "pdf") return { name, notes, bytes: await (await import("./pdf")).pdf(text, language, stem) }; // only in a browser
  if (make === "pptx") return { name, notes, bytes: (await import("./slides")).slides(text, language, stem) };
  if (make === "docx") return { name, notes, bytes: word(text) };
  if (make === "xlsx") return { name, notes, bytes: excel(rowsOf(text), notes) };
  if (make === "csv" || make === "tsv") text = harmless(text, make === "csv" ? "," : "\t", notes);
  if (!text.endsWith("\n")) text += "\n";
  return { name, notes, bytes: encode(text) };
}

/** The same from the `node` that react-markdown gives to the component for `pre`. */
export function blockOf(node) {
  const code = node?.children?.find((child) => child.tagName === "code");
  const words = (part) => (part.type === "text" ? part.value : (part.children ?? []).map(words).join(""));
  const named = [code?.properties?.className ?? []].flat().map((one) => /^language-(.+)$/.exec(one)?.[1]).find(Boolean);
  return { title: titleOf(code?.data?.meta), language: named ?? "", text: code ? words(code) : "" };
}

/** Whether the gateway had to end the answer early. Its last file is not complete then. */
export const isCut = (answer) =>
  /\n(\(The answer is cut off here\. Reply “continue” to get the rest\.\)|（回答到这里被截断了，回复“继续”可以接着写。）)\s*$/.test(answer);

/** Gives the file to the browser. Call it in the click of the button. */
export function save({ name, bytes }) {
  // Never another type: a page saved here would otherwise be able to run as part of this site, next to the keys.
  const url = URL.createObjectURL(new Blob([bytes], { type: "application/octet-stream" }));
  const link = document.createElement("a");
  link.href = url;
  link.download = name;
  link.click();
  setTimeout(() => URL.revokeObjectURL(url), 10_000);
}

// ── Tables ───────────────────────────────────────────────────

function parse(text, comma) {
  const rows = [];
  let row = [], cell = "", quoted = false, cells = 0;
  const next = () => {
    if (++cells > LIMITS.cells || row.length >= LIMITS.columns) throw new Error("This table is too large for a file.");
    row.push(cell);
    cell = "";
  };
  for (let i = 0; i < text.length; i++) {
    const c = text[i];
    if (quoted) {
      if (c !== '"') cell += c;
      else if (text[i + 1] === '"') cell += text[++i];
      else quoted = false;
    } else if (c === '"' && !cell.trim()) {
      quoted = true;
      cell = "";
    } else if (c === comma) next();
    else if (c === "\n") {
      next();
      rows.push(row);
      row = [];
    } else cell += c;
  }
  if (cell || row.length) {
    next();
    rows.push(row);
  }
  return rows;
}

export function rowsOf(text) {
  text = text.replace(/^\n+|\s+$/g, "");
  if (/^\s*\|/.test(text)) { // a Markdown table
    return text.split("\n").filter((line) => line.trim() && !/^[\s|:-]+$/.test(line)).map(cellsOf);
  }
  const first = text.split("\n", 1)[0];
  const many = (sign) => first.split(sign).length;
  return parse(text, many("\t") > many(",") ? "\t" : many(";") > many(",") ? ";" : ",");
}

const cellsOf = (line) =>
  line.trim().replace(/^\|/, "").replace(/(?<!\\)\|$/, "").split(/(?<!\\)\|/).map((cell) => cell.trim().replace(/\\\|/g, "|"));

const FUNCTIONS = new Set((
  "SUM SUMIF SUMIFS SUMPRODUCT SUBTOTAL AVERAGE AVERAGEIF AVERAGEIFS COUNT COUNTA COUNTBLANK COUNTIF COUNTIFS MIN MAX MEDIAN MODE LARGE SMALL " +
  "RANK STDEV STDEVP VAR VARP PERCENTILE QUARTILE CORREL SLOPE INTERCEPT FORECAST TREND GROWTH ROUND ROUNDUP ROUNDDOWN CEILING FLOOR INT TRUNC ABS SIGN MOD " +
  "POWER SQRT EXP LN LOG LOG10 PI PRODUCT QUOTIENT GCD LCM FACT COMBIN RAND RANDBETWEEN SIN COS TAN ASIN ACOS ATAN ATAN2 RADIANS DEGREES " +
  "IF IFERROR IFNA AND OR NOT TRUE FALSE ISBLANK ISERROR ISNUMBER ISTEXT ISNA NA CHOOSE MATCH INDEX VLOOKUP HLOOKUP LOOKUP ROW ROWS COLUMN COLUMNS " +
  "LEFT RIGHT MID LEN LOWER UPPER PROPER TRIM CLEAN FIND SEARCH SUBSTITUTE REPLACE REPT CONCATENATE TEXT VALUE EXACT CHAR CODE " +
  "DATE DATEVALUE DATEDIF DAY MONTH YEAR TODAY NOW HOUR MINUTE SECOND TIME WEEKDAY WEEKNUM EDATE EOMONTH NETWORKDAYS WORKDAY " +
  "PMT IPMT PPMT PV FV NPV IRR XIRR XNPV RATE NPER SLN DB DDB"
).split(" "));
const NEWER = new Set("XLOOKUP IFS SWITCH MAXIFS MINIFS CONCAT TEXTJOIN DAYS".split(" "));

const NO_ARGUMENTS = new Set("PI RAND TODAY NOW TRUE FALSE NA ROW COLUMN".split(" "));
const TOKEN = /\s*(?:(\d+(?:\.\d*)?(?:[eE][+-]?\d+)?|\.\d+)(?![\w.])|("(?:[^"]|""){0,250}")|(\$?[A-Za-z]{1,3}\$?[1-9]\d{0,6}|\$?[A-Za-z]{1,3}(?=:)|(?<=:)\$?[A-Za-z]{1,3})(?![\w.(])|([A-Za-z][A-Za-z0-9.]*)|(<>|<=|>=|[-+*/^&=<>%():,;]))/y;

/**
 * The formula if it only calculates inside of the table, or null: no links, other files, programs or
 * web addresses. It is read in full, because Excel reports a whole file as damaged for one mistake in one formula.
 */
function formula(cell) {
  if (!/^=./s.test(cell) || cell.length > 1000) return null;
  const tokens = [];
  TOKEN.lastIndex = 1;
  const text = cell.trimEnd();
  while (TOKEN.lastIndex < text.length) {
    const found = TOKEN.exec(text);
    if (!found) return null;
    const [, number, quoted, place, name, sign] = found;
    tokens.push(number ? ["value", number] : quoted ? ["value", quoted] : place ? ["place", place.toUpperCase()] : name ? ["name", name.toUpperCase()] : [sign, sign]);
  }
  const between = tokens.some(([kind]) => kind === ";") ? ";" : ","; // =IF(A1>1;2;3) in many countries, but never in the file
  let at = 0, deep = 0, out = "";
  const is = (...kinds) => kinds.includes(tokens[at]?.[0]);
  const take = (words = tokens[at][1]) => {
    out += words;
    at++;
    return true;
  };
  const one = () => {
    while (is("+", "-")) take();
    if (is("value")) take();
    else if (is("place")) {
      take();
      if (is(":")) {
        take();
        if (!is("place")) return false;
        take();
      } else if (!/\d/.test(tokens[at - 1][1])) return false;
    } else if (is("(")) {
      if (++deep > 40 || !take() || !all() || !is(")")) return false;
      take();
      deep--;
    } else if (is("name")) {
      const name = tokens[at][1];
      if (/^(TRUE|FALSE)$/.test(name) && tokens[at + 1]?.[0] !== "(") return take();
      if (!FUNCTIONS.has(name) && !NEWER.has(name)) return false;
      take(NEWER.has(name) ? `_xlfn.${name}` : name);
      if (++deep > 40 || !is("(")) return false;
      take();
      if (is(")") && !NO_ARGUMENTS.has(name)) return false;
      while (!is(")")) {
        if (!is(between) && !all()) return false;
        if (is(between)) take(",");
        else if (!is(")")) return false;
      }
      take();
      deep--;
    } else return false;
    while (is("%")) take();
    return true;
  };
  const all = () => {
    if (!one()) return false;
    while (is("+", "-", "*", "/", "^", "&", "=", "<>", "<=", ">=", "<", ">")) if (!take() || !one()) return false;
    return true;
  };
  return all() && at === tokens.length ? out : null;
}
const acts = (cell) => /^\s*=/.test(cell) ? !formula(cell.trim()) : /^\s*[+\-@]/.test(cell) && /[(|!]/.test(cell);
const WARNING = "Formulas that are not safe or not complete were turned into plain text.";

/** CSV as it was written, but no cell can start a program when Excel opens it. */
function harmless(text, comma, notes) {
  let rows = parse(text, comma);
  if (rows.some((row) => row.some(acts))) {
    notes.push(WARNING);
    const quoted = (cell) => (/["\n\t,;]/.test(cell) ? `"${cell.replace(/"/g, '""')}"` : cell);
    text = rows.map((row) => row.map((cell) => quoted(acts(cell) ? `'${cell.trim()}` : cell)).join(comma)).join("\n");
  }
  return /[^\x00-\x7f]/.test(text) ? `\ufeff${text}` : text; // Excel shows Chinese correctly only with this mark
}

const column = (n) => (n < 26 ? "" : column(Math.floor(n / 26) - 1)) + String.fromCharCode(65 + (n % 26));
const wide = (words) => [...words].reduce((sum, c) => sum + (c > "\u2e7f" ? 2 : 1), 0);

function excel(rows, notes) {
  const widths = [];
  const data = rows.map((row, y) => `<row r="${y + 1}">${row.map((raw, x) => {
    const cell = raw.trim(), at = `r="${column(x)}${y + 1}"`, bold = y ? 0 : 1;
    widths[x] = Math.min(60, Math.max(widths[x] ?? 8, /^=/.test(cell) ? 10 : wide(cell) + 2));
    if (!cell) return "";
    const counts = formula(cell);
    if (counts) return `<c ${at} s="${bold}"><f>${xml(counts)}</f></c>`;
    if (acts(cell) && !notes.includes(WARNING)) notes.push(WARNING);
    const [, digits, percent] = /^(-?(?:0|[1-9]\d*|[1-9]\d{0,2}(?:,\d{3})+)(?:\.\d+)?)(%?)$/.exec(cell) ?? [];
    if (digits && digits.replace(/\D/g, "").length <= 15) { // longer ones are numbers of cards or orders
      const value = Number(digits.replaceAll(",", "")), kind = percent ? 1 : digits.includes(",") ? (digits.includes(".") ? 3 : 2) : 0;
      return `<c ${at} s="${bold + 2 * kind}"><v>${percent ? value / 100 : value}</v></c>`;
    }
    return `<c ${at} t="inlineStr" s="${bold}"><is><t xml:space="preserve">${xml(cell.slice(0, 32_000))}</t></is></c>`;
  }).join("")}</row>`).join("");
  const main = 'xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"', font = '<sz val="11"/><name val="Calibri"/>';
  const look = (bold, format) => `<xf numFmtId="${format}" fontId="${bold}" fillId="0" borderId="0" xfId="0" applyFont="1" applyNumberFormat="1"/>`;
  return office("xl/workbook.xml", "spreadsheetml.sheet.main", {
    "xl/workbook.xml": `<workbook ${main} xmlns:r="${LINKS}/officeDocument/2006/relationships"><sheets><sheet name="Sheet1" sheetId="1" r:id="rId1"/></sheets><calcPr calcId="0" fullCalcOnLoad="1"/></workbook>`,
    "xl/worksheets/sheet1.xml": `<worksheet ${main}><sheetViews><sheetView workbookViewId="0"><pane ySplit="1" topLeftCell="A2" activePane="bottomLeft" state="frozen"/></sheetView></sheetViews>` +
      `<cols>${widths.map((width, i) => `<col min="${i + 1}" max="${i + 1}" width="${width}" customWidth="1"/>`).join("")}</cols><sheetData>${data}</sheetData></worksheet>`,
    "xl/styles.xml": `<styleSheet ${main}><fonts count="2"><font>${font}</font><font><b/>${font}</font></fonts><fills count="2"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill></fills>` +
      `<borders count="1"><border><left/><right/><top/><bottom/><diagonal/></border></borders><cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs>` +
      `<cellXfs count="8">${[0, 10, 3, 4].map((format) => look(0, format) + look(1, format)).join("")}</cellXfs></styleSheet>`,
  }, { worksheet: "worksheets/sheet1.xml", styles: "styles.xml" });
}

// ── Markdown to Word ─────────────────────────────────────────

// ChatGPT often types its bullets, which Markdown does not know: without this they all end up in one line.
const LIST = /^( {0,40})([-*+](?= )|\d{1,9}[.)](?= )|[•●◦▪‣]) *(.*)$/;
const RIGHT_TO_LEFT = /^[^\p{L}]*[\u0590-\u08ff\ufb1d-\ufefc]/u;

function word(markdown) {
  const lines = markdown.replace(/\t/g, "    ").split("\n"), body = [], numbers = [];
  let levels = []; // the lists that are open here: { indent, id }
  const paragraph = (words, look = "", space = "") => { // Word wants <w:bidi/> between the two
    const rtl = RIGHT_TO_LEFT.test(words);
    return `<w:p><w:pPr>${look}${rtl ? "<w:bidi/>" : ""}${space}</w:pPr>${inline(words, rtl)}</w:p>`;
  };
  const code = (line) => `<w:p><w:pPr><w:pStyle w:val="Code"/></w:pPr>${run(line)}</w:p>`;
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i].trimEnd(), plain = line.trimStart();
    if (!plain) continue;
    const fence = /^(`{3,}|~{3,})([^`]*)$/.exec(plain), item = LIST.exec(line);
    if (!fence && !item && !/^ {2}/.test(line)) levels = [];
    if (fence) {
      const inside = [], left = line.length - plain.length;
      while (++i < lines.length && !(lines[i].trim().startsWith(fence[1]) && !lines[i].trim().replaceAll(fence[1][0], ""))) {
        inside.push(lines[i].slice(Math.min(left, lines[i].length - lines[i].trimStart().length)));
      }
      body.push(...(inside.length ? inside : [""]).map(code));
    } else if (/^#{1,6} /.test(plain)) {
      const [, marks, words] = /^(#+) +(.*)$/.exec(`${plain} `);
      body.push(paragraph(words.trim().replace(/ #+$/, ""), `<w:pStyle w:val="Heading${marks.length}"/>`));
    } else if (/^([-*_])( *\1){2,}$/.test(plain)) {
      body.push('<w:p><w:pPr><w:pBdr><w:bottom w:val="single" w:sz="6" w:space="1" w:color="999999"/></w:pBdr></w:pPr></w:p>');
    } else if (plain.includes("|") && /^\|?( *:?-+:? *\|)+( *:?-+:? *)?$/.test((lines[i + 1] ?? "").trim())) {
      const rows = [cellsOf(plain)];
      for (i += 2; i < lines.length && lines[i].trim() && lines[i].includes("|"); i++) rows.push(cellsOf(lines[i]));
      i--;
      body.push(table(rows, paragraph));
    } else if (item) {
      const [, blanks, mark, words] = item, indent = blanks.length, ordered = /\d/.test(mark);
      while (levels.length && indent < levels.at(-1).indent) levels.pop();
      if (!levels.length || indent > levels.at(-1).indent + 1) levels.push({ indent });
      const level = levels.at(-1), deep = Math.min(levels.length, 9) - 1;
      if (level.ordered !== ordered) {
        level.ordered = ordered;
        level.id = ordered ? numbers.push({ start: parseInt(mark, 10), deep }) + 1 : 1; // every numbered list counts for itself
      }
      const words2 = words.replace(/^\[( |x|X)\] /, (_, done) => (done === " " ? "☐ " : "☑ "));
      body.push(paragraph(words2, `<w:numPr><w:ilvl w:val="${deep}"/><w:numId w:val="${level.id}"/></w:numPr>`));
    } else {
      const quote = plain.startsWith(">"), text = [plain.replace(/^>+ ?/, "") + (/ {2}$/.test(lines[i]) ? "\n" : "")];
      while (i + 1 < lines.length && lines[i + 1].trim() && !/^\s*(#{1,6} |`{3}|~{3}|\||([-*_])( *\2){2,}\s*$)/.test(lines[i + 1]) && !LIST.test(lines[i + 1]) && lines[i + 1].trimStart().startsWith(">") === quote) {
        const more = lines[++i];
        text.push(more.trim().replace(/^>+ ?/, "") + (/ {2}$/.test(more) ? "\n" : ""));
      }
      const words = text.reduce((all, one) => all + (/[\n\u2e80-\u9fff\uff00-\uffef]/.test(all.at(-1) ?? "\n") ? "" : " ") + one).trimEnd();
      body.push(paragraph(words, quote ? '<w:pStyle w:val="Quote"/>' : "", levels.length && !quote ? `<w:ind w:left="${360 * levels.length + 360}"/>` : ""));
    }
  }
  const main = 'xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"';
  const list = (id, format, sign) => `<w:abstractNum w:abstractNumId="${id}"><w:multiLevelType w:val="hybridMultilevel"/>${Array.from({ length: 9 }, (_, n) =>
    `<w:lvl w:ilvl="${n}"><w:start w:val="1"/><w:numFmt w:val="${format}"/><w:lvlText w:val="${sign(n)}"/><w:lvlJc w:val="left"/><w:pPr><w:ind w:left="${360 * n + 720}" w:hanging="360"/></w:pPr></w:lvl>`).join("")}</w:abstractNum>`;
  const style = (id, name, paragraphs, runs) => `<w:style w:type="paragraph" w:styleId="${id}"><w:name w:val="${name}"/><w:basedOn w:val="Normal"/><w:pPr>${paragraphs}</w:pPr><w:rPr>${runs}</w:rPr></w:style>`;
  return office("word/document.xml", "wordprocessingml.document.main", {
    "word/document.xml": `<w:document ${main}><w:body>${body.join("")}<w:sectPr><w:pgSz w:w="11906" w:h="16838"/><w:pgMar w:top="1304" w:right="1304" w:bottom="1304" w:left="1304" w:header="708" w:footer="708" w:gutter="0"/></w:sectPr></w:body></w:document>`,
    "word/styles.xml": `<w:styles ${main}><w:docDefaults><w:rPrDefault><w:rPr><w:rFonts w:ascii="Calibri" w:hAnsi="Calibri" w:eastAsia="Microsoft YaHei" w:cs="Arial"/><w:sz w:val="22"/><w:szCs w:val="22"/></w:rPr></w:rPrDefault>` +
      '<w:pPrDefault><w:pPr><w:spacing w:after="120" w:line="276" w:lineRule="auto"/></w:pPr></w:pPrDefault></w:docDefaults><w:style w:type="paragraph" w:default="1" w:styleId="Normal"><w:name w:val="Normal"/></w:style>' +
      [36, 30, 26, 24, 22, 22].map((size, n) => style(`Heading${n + 1}`, `heading ${n + 1}`, `<w:keepNext/><w:spacing w:before="${n ? 240 : 120}" w:after="100"/><w:outlineLvl w:val="${n}"/>`, `<w:b/><w:bCs/><w:sz w:val="${size}"/><w:szCs w:val="${size}"/>`)).join("") +
      style("Code", "Code", '<w:shd w:val="clear" w:color="auto" w:fill="F3F3F3"/><w:spacing w:after="0" w:line="240" w:lineRule="auto"/>', '<w:rFonts w:ascii="Consolas" w:hAnsi="Consolas"/><w:sz w:val="19"/>') +
      style("Quote", "Quote", '<w:pBdr><w:left w:val="single" w:sz="18" w:space="8" w:color="BBBBBB"/></w:pBdr><w:ind w:left="240"/>', '<w:color w:val="555555"/>') + "</w:styles>",
    "word/numbering.xml": `<w:numbering ${main}>${list(0, "bullet", (n) => "•◦▪"[n % 3])}${list(1, "decimal", (n) => `%${n + 1}.`)}<w:num w:numId="1"><w:abstractNumId w:val="0"/></w:num>` +
      numbers.map(({ start, deep }, i) => `<w:num w:numId="${i + 2}"><w:abstractNumId w:val="1"/><w:lvlOverride w:ilvl="${deep}"><w:startOverride w:val="${start}"/></w:lvlOverride></w:num>`).join("") + "</w:numbering>",
  }, { styles: "styles.xml", numbering: "numbering.xml" });
}

function table(rows, paragraph) {
  const columns = Math.min(63, Math.max(...rows.map((row) => row.length))), width = Math.floor(9298 / columns); // Word takes 63 at most
  const line = ["top", "left", "bottom", "right", "insideH", "insideV"].map((side) => `<w:${side} w:val="single" w:sz="4" w:space="0" w:color="A6A6A6"/>`).join("");
  return `<w:tbl><w:tblPr><w:tblW w:w="${width * columns}" w:type="dxa"/><w:tblBorders>${line}</w:tblBorders><w:tblCellMar><w:left w:w="100" w:type="dxa"/><w:right w:w="100" w:type="dxa"/></w:tblCellMar></w:tblPr>` +
    `<w:tblGrid>${`<w:gridCol w:w="${width}"/>`.repeat(columns)}</w:tblGrid>${rows.map((row, y) => `<w:tr>${y ? "" : "<w:trPr><w:tblHeader/></w:trPr>"}${Array.from({ length: columns }, (_, x) =>
      `<w:tc><w:tcPr><w:tcW w:w="${width}" w:type="dxa"/>${y ? "" : '<w:shd w:val="clear" w:color="auto" w:fill="EDEDED"/>'}</w:tcPr>${paragraph(y || !row[x] ? row[x] ?? "" : `**${row[x].replaceAll("**", "")}**`, "", '<w:spacing w:before="40" w:after="40"/>')}</w:tc>`).join("")}</w:tr>`).join("")}</w:tbl><w:p/>`;
}

function run(words, { bold, italic, gone, code } = {}, rtl = false) {
  const look = `${code ? '<w:rFonts w:ascii="Consolas" w:hAnsi="Consolas"/>' : ""}${bold ? "<w:b/><w:bCs/>" : ""}${italic ? "<w:i/><w:iCs/>" : ""}${gone ? "<w:strike/>" : ""}${code ? '<w:shd w:val="clear" w:color="auto" w:fill="F3F3F3"/>' : ""}${rtl ? "<w:rtl/>" : ""}`;
  return words.split("\n").map((line, i) => (i ? "<w:r><w:br/></w:r>" : "") + (line && `<w:r>${look && `<w:rPr>${look}</w:rPr>`}<w:t xml:space="preserve">${xml(line)}</w:t></w:r>`)).join("");
}

/** Bold, italic, struck out, code and links of one paragraph. Addresses are written out: nothing in the file can be clicked. */
function inline(text, rtl) {
  text = text.replace(/<br\s*\/?>/gi, "\n").replace(/!?\[([^\[\]\n]{0,500})\]\((https?:\/\/[^\s()<>]{1,2000})(?: "[^"\n]{0,300}")?\)/g, (_, label, url) => (label && label !== url ? `${label} (${url})` : url));
  const look = {}, done = [], hopeless = new Set(); // marks without a second one: looked for only once
  let words = "";
  const end = () => {
    if (words) done.push(run(words, look, rtl));
    words = "";
  };
  for (let i = 0; i < text.length;) {
    const c = text[i];
    if (c === "\\" && /[!-/:-@[-`{-~]/.test(text[i + 1] ?? "")) {
      words += text[i + 1];
      i += 2;
      continue;
    }
    if (!"`*_~".includes(c)) {
      words += c;
      i++;
      continue;
    }
    let long = 1;
    while (text[i + long] === c) long++;
    if (c === "`") {
      let close = hopeless.has(long) ? -1 : i + long;
      while (close >= 0 && (close = text.indexOf("`".repeat(long), close)) >= 0) {
        let more = long;
        while (text[close + more] === "`") more++;
        if (more === long) break;
        close += more;
      }
      if (close < 0) {
        hopeless.add(long);
        words += "`".repeat(long);
        i += long;
      } else {
        end();
        done.push(run(text.slice(i + long, close).replace(/^ (.*[^ ].*) $/s, "$1"), { ...look, code: true }, rtl));
        i = close + long;
      }
      continue;
    }
    const before = text[i - 1] ?? " ", after = text[i + long] ?? " ", letter = /[\p{L}\p{N}]/u;
    const opens = !/\s/.test(after) && !(c === "_" && letter.test(before)), closes = !/\s/.test(before) && !(c === "_" && letter.test(after));
    const wanted = c === "~" ? (long === 2 ? ["gone"] : []) : long === 1 ? ["italic"] : long === 2 ? ["bold"] : long === 3 ? ["bold", "italic"] : [];
    const on = wanted.length > 0 && wanted.every((one) => look[one]);
    if (wanted.length && (on ? closes : opens && text.indexOf(c.repeat(long), i + long) > 0)) {
      end();
      for (const one of wanted) look[one] = !on;
    } else words += c.repeat(long);
    i += long;
  }
  end();
  return done.join("");
}

// ── Office files are ZIP files with XML in them ──────────────

const LINKS = "http://schemas.openxmlformats.org";
export const xml = (words) => words.replace(/[\u0000-\u0008\u000b\u000c\u000e-\u001f\ufffe\uffff]/g, "").replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");

function office(start, type, parts, links) {
  const folder = start.split("/")[0], kind = type.split(".")[0], prefix = "application/vnd.openxmlformats-";
  const relations = (all) => `<Relationships xmlns="${LINKS}/package/2006/relationships">${all.map(([name, target], i) => `<Relationship Id="rId${i + 1}" Type="${LINKS}/officeDocument/2006/relationships/${name}" Target="${target}"/>`).join("")}</Relationships>`;
  const typeOf = (name) => (name === start ? `officedocument.${type}` : `officedocument.${kind}.${name.includes("sheet") ? "worksheet" : /(\w+)\.xml$/.exec(name)[1]}`);
  return zip({
    "[Content_Types].xml": `<Types xmlns="${LINKS}/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/>` +
      `${Object.keys(parts).map((name) => `<Override PartName="/${name}" ContentType="${prefix}${typeOf(name)}+xml"/>`).join("")}</Types>`,
    "_rels/.rels": relations([["officeDocument", start]]),
    ...parts,
    [`${folder}/_rels/${start.split("/")[1]}.rels`]: relations(Object.entries(links)),
  });
}

const CRC = Uint32Array.from({ length: 256 }, (_, n) => {
  for (let k = 0; k < 8; k++) n = n & 1 ? 0xedb88320 ^ (n >>> 1) : n >>> 1;
  return n;
});

export function zip(parts) {
  const files = [], directory = [];
  let at = 0;
  const numbers = (...pairs) => {
    const view = new DataView(new ArrayBuffer(pairs.reduce((sum, [size]) => sum + size, 0)));
    let to = 0;
    for (const [size, value] of pairs) {
      size === 4 ? view.setUint32(to, value, true) : view.setUint16(to, value, true);
      to += size;
    }
    return new Uint8Array(view.buffer);
  };
  for (const [title, words] of Object.entries(parts)) {
    const name = new TextEncoder().encode(title), data = new TextEncoder().encode(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n${words}`);
    let crc = -1;
    for (const byte of data) crc = CRC[(crc ^ byte) & 255] ^ (crc >>> 8);
    const same = [[2, 20], [2, 0], [2, 0], [2, 0], [2, 0x21], [4, ~crc >>> 0], [4, data.length], [4, data.length], [2, name.length], [2, 0]];
    files.push(numbers([4, 0x04034b50], ...same), name, data);
    directory.push(numbers([4, 0x02014b50], [2, 20], ...same, [2, 0], [2, 0], [2, 0], [4, 0], [4, at]), name);
    at += 30 + name.length + data.length;
  }
  const size = directory.reduce((sum, part) => sum + part.length, 0), count = Object.keys(parts).length;
  const all = [...files, ...directory, numbers([4, 0x06054b50], [2, 0], [2, 0], [2, count], [2, count], [4, size], [4, at], [2, 0])];
  const bytes = new Uint8Array(all.reduce((sum, part) => sum + part.length, 0));
  let to = 0;
  for (const part of all) {
    bytes.set(part, to);
    to += part.length;
  }
  return bytes;
}

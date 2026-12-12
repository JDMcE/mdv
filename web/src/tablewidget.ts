// Interactive rendered table editor for Live Preview mode.
// Keeps tables rendered as HTML <table> while editing cells in place.

import { isolateHistory, redo, undo } from "@codemirror/commands";
import { openSearchPanel } from "@codemirror/search";
import { EditorState, Facet, Prec, StateEffect, StateField } from "@codemirror/state";
import { EditorView, keymap, ViewPlugin, ViewUpdate, WidgetType } from "@codemirror/view";
import type { LinkHost } from "./livepreview";
import { settings } from "./settings";
import * as tables from "./tables";
import { contextMenu, MenuItem } from "./ui";

/** Provides the editor's save callback so Mod-s works inside widgets. */
export const saveFacet = Facet.define<() => void, (() => void) | null>({
  combine: (values) => values[0] ?? null,
});

/** Temporarily show a table as raw markdown (until the cursor leaves it). */
export const setRawTable = StateEffect.define<number | null>();

export const rawTableField = StateField.define<number | null>({
  create: () => null,
  update(value, tr) {
    let next = value;
    if (next !== null && tr.docChanged) next = tr.changes.mapPos(next);
    let explicit = false;
    for (const e of tr.effects) {
      if (e.is(setRawTable)) {
        next = e.value;
        explicit = true;
      }
    }
    if (next !== null && !explicit && (tr.selection || tr.docChanged)) {
      const t = tables.tableAt(tr.state, Math.min(next, tr.state.doc.length));
      if (!t) return null;
      const inside = tr.state.selection.ranges.some((r) => r.to >= t.from && r.from <= t.to);
      if (!inside) return null;
      next = t.from;
    }
    return next;
  },
});

/**
 * True when the table covering [from, to] should fall back to raw markdown:
 * either the user asked for "Edit as Markdown", or a non-empty selection
 * (e.g. Ctrl+F match, vault search jump, or drag-select) intersects it.
 */
export function isRawTable(state: EditorState, from: number, to: number): boolean {
  const raw = state.field(rawTableField, false);
  if (raw !== null && raw !== undefined && raw >= from && raw <= to) return true;
  const len = state.doc.length;
  for (const r of state.selection.ranges) {
    if (!r.empty && !(r.from === 0 && r.to === len) && r.to >= from && r.from <= to) return true;
  }
  return false;
}

// ---------- shared reader loader & height cache ----------

let readerMod: typeof import("./reader") | null = null;
let readerLoading: Promise<typeof import("./reader")> | null = null;
function withReader(f: (r: typeof import("./reader")) => void) {
  if (readerMod) return f(readerMod);
  (readerLoading ??= import("./reader").then((r) => (readerMod = r))).then(f);
}

const tableHeights = new Map<string, number>();

function followLink(e: MouseEvent, host: LinkHost): boolean {
  const a = (e.target as HTMLElement).closest<HTMLAnchorElement>("a");
  if (!a) return false;
  e.preventDefault();
  const mod = e.ctrlKey || e.metaKey;
  const where = mod && e.shiftKey ? "side" : mod;
  if (a.dataset.target !== undefined) host.follow(a.dataset.target, true, where);
  else if (a.dataset.href) host.follow(a.dataset.href, false, where);
  else if (a.href && a.target === "_blank") window.open(a.href, "_blank", "noopener,noreferrer");
  return true;
}

/** Exact document position of cell `(row, col)` in `t` (works on unformatted tables too). */
function cellDocPos(state: EditorState, t: tables.Table, row: number, col: number): number {
  const doc = state.doc;
  const firstLine = doc.lineAt(t.from).number;
  const lineNo = Math.min(firstLine + (row === 0 ? 0 : row + 1), doc.lines);
  const line = doc.line(lineNo);
  const text = line.text;
  let i = t.prefix.length;
  while (i < text.length && /[ \t]/.test(text[i])) i++;
  if (text[i] === "|") i++;
  let c = 0;
  let start = i;
  for (; i <= text.length; i++) {
    const end = i === text.length;
    if (end || (text[i] === "|" && (i === 0 || text[i - 1] !== "\\"))) {
      if (c === col) {
        let a = start;
        while (a < i && text[a] === " ") a++;
        return line.from + a;
      }
      c++;
      start = i + 1;
    }
  }
  return line.from;
}

/** Row (0 = header) and column of a rendered table cell. */
function cellOf(el: HTMLElement): tables.CellRef | null {
  const cell = el.closest("td, th");
  const tr = cell?.parentElement as HTMLTableRowElement | null;
  if (!cell || !tr) return null;
  const inBody = tr.parentElement?.tagName === "TBODY";
  return { row: inBody ? tr.sectionRowIndex + 1 : 0, col: [...tr.children].indexOf(cell) };
}

/** Estimate a character offset inside `decoded` from a click on rendered cell `el`. */
function caretOffsetFromPoint(el: HTMLElement, x: number, y: number, decoded: string): "start" | "end" | number {
  if (!decoded) return 0;
  let node: Node | null = null;
  let offset = 0;
  const doc = document as Document & {
    caretPositionFromPoint?: (x: number, y: number) => { offsetNode: Node; offset: number } | null;
    caretRangeFromPoint?: (x: number, y: number) => Range | null;
  };
  if (doc.caretPositionFromPoint) {
    const pos = doc.caretPositionFromPoint(x, y);
    if (pos) {
      node = pos.offsetNode;
      offset = pos.offset;
    }
  } else if (doc.caretRangeFromPoint) {
    const range = doc.caretRangeFromPoint(x, y);
    if (range) {
      node = range.startContainer;
      offset = range.startOffset;
    }
  }
  if (!node || !el.contains(node)) return "end";

  // Plain-text cell: exact character offset across all text nodes.
  if (el.textContent === decoded) {
    let total = 0;
    const walker = document.createTreeWalker(el, NodeFilter.SHOW_TEXT);
    for (let cur = walker.nextNode(); cur; cur = walker.nextNode()) {
      if (cur === node) return Math.min(total + offset, decoded.length);
      total += cur.textContent?.length ?? 0;
    }
    return "end";
  }

  // Formatted cell: if the clicked text node occurs uniquely in the source, map directly.
  if (node.nodeType === Node.TEXT_NODE && node.textContent) {
    const chunk = node.textContent;
    const idx = decoded.indexOf(chunk);
    if (idx >= 0 && idx === decoded.lastIndexOf(chunk)) {
      return Math.min(idx + offset, decoded.length);
    }
  }
  return "end";
}

/** Wrap/unwrap the textarea selection with `mark` (matching editor.ts Mod-b/i/etc.). */
function wrapTextarea(ta: HTMLTextAreaElement, mark: string) {
  const s = ta.selectionStart;
  const e = ta.selectionEnd;
  const n = mark.length;
  const v = ta.value;
  if (v.slice(s - n, s) === mark && v.slice(e, e + n) === mark) {
    ta.value = v.slice(0, s - n) + v.slice(s, e) + v.slice(e + n);
    ta.setSelectionRange(s - n, e - n);
  } else {
    ta.value = v.slice(0, s) + mark + v.slice(s, e) + mark + v.slice(e);
    ta.setSelectionRange(s + n, e + n);
  }
}

function insertLinkInTextarea(ta: HTMLTextAreaElement) {
  const s = ta.selectionStart;
  const e = ta.selectionEnd;
  const v = ta.value;
  const sel = v.slice(s, e);
  if (/^https?:\/\//.test(sel)) {
    ta.value = v.slice(0, s) + `[](${sel})` + v.slice(e);
    ta.setSelectionRange(s + 1, s + 1);
  } else {
    ta.value = v.slice(0, s) + `[[${sel}]]` + v.slice(e);
    const pos = sel ? s + sel.length + 4 : s + 2;
    ta.setSelectionRange(pos, pos);
  }
}

/** Check whether the textarea fits on a single visual line. */
function isSingleVisualLine(ta: HTMLTextAreaElement): boolean {
  if (ta.value.includes("\n")) return false;
  const lh = parseFloat(getComputedStyle(ta).lineHeight) || 24;
  return ta.offsetHeight < lh * 1.6;
}

// ---------- interactive table controller ----------

const editors = new WeakMap<HTMLElement, TableEditor>();

class TableEditor {
  readonly wrap: HTMLElement;
  private readonly box: HTMLElement;
  private readonly tableEl: HTMLTableElement;
  private readonly thead: HTMLTableSectionElement;
  private readonly tbody: HTMLTableSectionElement;
  private ro: ResizeObserver | null = null;
  private heightKey: string;

  private active: tables.CellRef | null = null;
  private editorWrap: HTMLElement | null = null;
  private textarea: HTMLTextAreaElement | null = null;
  private dirty = false;
  private composing = false;
  private selfSyncing = false;
  private switching = false;

  constructor(
    private view: EditorView,
    private data: tables.TableData,
    private path: string,
    private host: LinkHost,
    private filesVersion: number,
    src: string,
  ) {
    this.heightKey = "t:" + src;
    this.wrap = document.createElement("div");
    this.wrap.className = "cm-lp-table reader" + (data.prefix.includes(">") ? " cm-lp-table-quoted" : "");

    this.box = document.createElement("div");
    this.box.className = "cm-lp-table-box";
    this.tableEl = document.createElement("table");
    this.thead = document.createElement("thead");
    this.tbody = document.createElement("tbody");
    this.tableEl.append(this.thead, this.tbody);
    this.box.append(this.tableEl);
    this.wrap.append(this.box);

    this.addControls();
    this.buildRows();
    this.bindEvents();

    this.ro = new ResizeObserver(() => {
      if (!this.wrap.isConnected) return this.ro?.disconnect();
      const h = this.wrap.offsetHeight;
      if (h && h !== tableHeights.get(this.heightKey)) {
        tableHeights.set(this.heightKey, h);
        this.view.requestMeasure();
      }
    });
    this.ro.observe(this.wrap);

    if (!readerMod) {
      withReader(() => {
        if (this.wrap.isConnected) {
          this.renderAllInactive();
          this.view.requestMeasure();
        }
      });
    }
  }

  private addControls() {
    const button = (cls: string, text: string, title: string, run: (e: MouseEvent) => void) => {
      const b = document.createElement("button");
      b.type = "button";
      b.className = cls;
      b.title = title;
      b.tabIndex = -1;
      b.textContent = text;
      b.onmousedown = (e) => e.preventDefault();
      b.onclick = (e) => {
        e.preventDefault();
        e.stopPropagation();
        run(e);
      };
      this.box.append(b);
    };
    button("cm-lp-table-add col", "+", "Add column", () => {
      const col = this.data.aligns.length;
      const row = this.active?.row ?? 0;
      this.mutate((t) => tables.insertCol(t, t.aligns.length), { row, col });
    });
    button("cm-lp-table-add row", "+", "Add row", () => {
      const row = this.data.rows.length;
      this.mutate((t) => tables.insertRow(t, t.rows.length), { row, col: 0 });
    });
    button("cm-lp-table-add menu-btn", "⋯", "Table options", (e) => {
      const rect = (e.currentTarget as HTMLElement).getBoundingClientRect();
      const ref = this.active ?? { row: 0, col: 0 };
      const items = this.buildMenu(ref);
      if (items.length) contextMenu(rect.right, rect.bottom + 2, items);
    });
  }

  private buildRows() {
    const cols = this.data.aligns.length;
    const headTr = document.createElement("tr");
    for (let c = 0; c < cols; c++) {
      const th = document.createElement("th");
      th.style.textAlign = this.data.aligns[c] || "";
      this.renderCell(th, this.data.rows[0]?.[c] ?? "");
      headTr.append(th);
    }
    this.thead.replaceChildren(headTr);

    const frag = document.createDocumentFragment();
    for (let r = 1; r < this.data.rows.length; r++) {
      const tr = document.createElement("tr");
      for (let c = 0; c < cols; c++) {
        const td = document.createElement("td");
        td.style.textAlign = this.data.aligns[c] || "";
        this.renderCell(td, this.data.rows[r]?.[c] ?? "");
        tr.append(td);
      }
      frag.append(tr);
    }
    this.tbody.replaceChildren(frag);
  }

  private cellEl(row: number, col: number): HTMLTableCellElement | null {
    const tr = row === 0 ? this.thead.rows[0] : this.tbody.rows[row - 1];
    return (tr?.cells[col] as HTMLTableCellElement | undefined) ?? null;
  }

  private renderCell(el: HTMLElement, md: string) {
    if (readerMod) {
      readerMod.renderInline(el, md, this.path);
    } else {
      el.textContent = tables.decodeCell(md);
    }
  }

  private renderAllInactive() {
    for (let r = 0; r < this.data.rows.length; r++) {
      for (let c = 0; c < this.data.aligns.length; c++) {
        if (this.active && this.active.row === r && this.active.col === c) continue;
        const el = this.cellEl(r, c);
        if (el) this.renderCell(el, this.data.rows[r][c] ?? "");
      }
    }
  }

  private tablePos(): number | null {
    if (!this.wrap.isConnected || !this.view.contentDOM.contains(this.wrap)) return null;
    try {
      return this.view.posAtDOM(this.wrap);
    } catch {
      return null;
    }
  }

  private currentTable(): tables.Table | null {
    const pos = this.tablePos();
    return pos === null ? null : tables.tableAt(this.view.state, pos);
  }

  private bindEvents() {
    this.wrap.oncontextmenu = (e) => {
      const ref = cellOf(e.target as HTMLElement);
      if (!ref) return;
      e.preventDefault();
      this.syncActiveCell();
      const items = this.buildMenu(ref);
      if (items.length) contextMenu(e.clientX, e.clientY, items);
    };

    this.wrap.onmousedown = (e) => {
      if (e.button === 2) {
        e.preventDefault();
        return;
      }
      if (e.button !== 0) return;
      const target = e.target as HTMLElement;
      if (target.closest(".cm-lp-table-add")) return;
      if (this.textarea && (target === this.textarea || this.editorWrap?.contains(target))) {
        return; // let native selection & caret work inside the active textarea
      }

      const ref = cellOf(target);
      if (!ref) {
        // Clicked blank margin outside the table box.
        if (this.active) {
          this.syncActiveCell();
          this.closeCell();
        }
        return;
      }

      // Clicking a rendered link in an inactive cell follows it (Alt+click edits the cell instead).
      const isActiveCell = this.active?.row === ref.row && this.active?.col === ref.col;
      if (!isActiveCell && !e.altKey && followLink(e, this.host)) return;

      e.preventDefault();
      if (isActiveCell && this.textarea) {
        this.textarea.focus({ preventScroll: true });
        return;
      }
      const el = this.cellEl(ref.row, ref.col);
      const decoded = tables.decodeCell(this.data.rows[ref.row]?.[ref.col] ?? "");
      const offset = el ? caretOffsetFromPoint(el, e.clientX, e.clientY, decoded) : "end";
      this.openCell(ref.row, ref.col, offset);
    };
  }

  /** Open cell (row, col) for inline editing inside the rendered table. */
  openCell(row: number, col: number, at: "start" | "end" | number = "end") {
    const maxRow = this.data.rows.length - 1;
    const maxCol = this.data.aligns.length - 1;
    if (maxRow < 0 || maxCol < 0) return;
    row = Math.max(0, Math.min(row, maxRow));
    col = Math.max(0, Math.min(col, maxCol));

    if (this.active && this.active.row === row && this.active.col === col && this.textarea) {
      this.textarea.focus({ preventScroll: true });
      const len = this.textarea.value.length;
      const pos = at === "start" ? 0 : at === "end" ? len : Math.max(0, Math.min(at, len));
      this.textarea.setSelectionRange(pos, pos);
      return;
    }

    if (this.active) {
      this.switching = true;
      this.syncActiveCell();
      this.closeCell();
      this.switching = false;
    }

    const el = this.cellEl(row, col);
    if (!el) return;

    const text = tables.decodeCell(this.data.rows[row]?.[col] ?? "");
    const ed = document.createElement("div");
    ed.className = "cm-lp-cell-edit";
    ed.dataset.value = text;

    const ta = document.createElement("textarea");
    ta.rows = 1;
    ta.value = text;
    ta.spellcheck = settings.get().spellcheck;
    ta.setAttribute("aria-label", row === 0 ? `Header column ${col + 1}` : `Row ${row}, column ${col + 1}`);
    ed.append(ta);

    el.classList.add("cm-lp-cell-active");
    el.replaceChildren(ed);

    this.active = { row, col };
    this.editorWrap = ed;
    this.textarea = ta;
    this.dirty = false;
    this.composing = false;

    ta.addEventListener("compositionstart", () => {
      this.composing = true;
    });
    ta.addEventListener("compositionend", () => {
      this.composing = false;
      ed.dataset.value = ta.value;
      this.syncActiveCell();
    });
    ta.addEventListener("input", () => {
      ed.dataset.value = ta.value;
      if (!this.composing) this.syncActiveCell();
    });
    ta.addEventListener("keydown", (e) => this.onKeyDown(e));
    ta.addEventListener("blur", () => {
      if (this.switching) return;
      this.syncActiveCell();
      this.closeCell();
    });

    ta.focus({ preventScroll: true });
    const pos = at === "start" ? 0 : at === "end" ? text.length : Math.max(0, Math.min(at, text.length));
    ta.setSelectionRange(pos, pos);
    el.scrollIntoView({ block: "nearest", inline: "nearest" });

    // Keep CodeMirror's selection aligned with this cell (for status bar & active line).
    // Because `ta` already has DOM focus, CM will not steal focus.
    const t = this.currentTable();
    if (t) {
      const anchor = cellDocPos(this.view.state, t, row, col);
      if (this.view.state.selection.main.head !== anchor || !this.view.state.selection.main.empty) {
        this.view.dispatch({ selection: { anchor } });
      }
    }
  }

  private closeCell() {
    if (!this.active) return;
    const { row, col } = this.active;
    const el = this.cellEl(row, col);
    this.active = null;
    this.editorWrap = null;
    this.textarea = null;
    this.dirty = false;
    this.composing = false;
    if (el) {
      el.classList.remove("cm-lp-cell-active");
      this.renderCell(el, this.data.rows[row]?.[col] ?? "");
    }
    this.view.requestMeasure();
  }

  private syncActiveCell() {
    if (!this.active || !this.textarea) return;
    const { row, col } = this.active;
    const encoded = tables.encodeCell(this.textarea.value);
    if (encoded === (this.data.rows[row]?.[col] ?? "")) return;
    const t = this.currentTable();
    if (!t || !t.rows[row]) return;
    t.rows[row][col] = encoded;
    this.data.rows[row][col] = encoded;
    const annotations = this.dirty ? undefined : isolateHistory.of("before");
    this.dirty = true;
    this.selfSyncing = true;
    try {
      tables.writeTable(
        this.view,
        t,
        { row, col, offset: Math.min(this.textarea.selectionStart, encoded.length) },
        { scroll: false, annotations },
      );
    } finally {
      this.selfSyncing = false;
    }
    this.view.requestMeasure();
  }

  private mutate(fn: (t: tables.Table) => unknown, focus?: tables.CellRef | null) {
    this.syncActiveCell();
    const t = this.currentTable();
    if (!t || fn(t) === false) return;
    const hadActive = !!this.active;
    if (this.active) {
      this.switching = true;
      this.closeCell();
      this.switching = false;
    }
    tables.writeTable(this.view, t, focus ?? undefined, {
      scroll: false,
      annotations: isolateHistory.of("before"),
    });
    if (focus) {
      this.openCell(focus.row, focus.col, "end");
    } else if (hadActive) {
      // Keep editor usable even if no explicit focus target was given.
    }
  }

  private onKeyDown(e: KeyboardEvent) {
    const ta = this.textarea;
    const act = this.active;
    if (!ta || !act) return;
    const mod = e.ctrlKey || e.metaKey;
    const k = e.key.toLowerCase();
    const rows = this.data.rows.length;
    const cols = this.data.aligns.length;

    // Formatting & editor shortcuts inside a cell.
    if (mod && !e.altKey) {
      if (!e.shiftKey && k === "s") {
        e.preventDefault();
        e.stopPropagation();
        this.syncActiveCell();
        this.view.state.facet(saveFacet)?.();
        return;
      }
      if (!e.shiftKey && k === "z") {
        e.preventDefault();
        e.stopPropagation();
        this.runHistory(undo);
        return;
      }
      if ((e.shiftKey && k === "z") || (!e.shiftKey && k === "y")) {
        e.preventDefault();
        e.stopPropagation();
        this.runHistory(redo);
        return;
      }
      if (!e.shiftKey && (k === "f" || k === "h")) {
        e.preventDefault();
        e.stopPropagation();
        this.syncActiveCell();
        this.closeCell();
        openSearchPanel(this.view);
        return;
      }
      if (!e.shiftKey && k === "b") return this.applyWrap(e, "**");
      if (!e.shiftKey && k === "i") return this.applyWrap(e, "*");
      if (e.shiftKey && k === "x") return this.applyWrap(e, "~~");
      if (e.shiftKey && k === "h") return this.applyWrap(e, "==");
      if (!e.shiftKey && e.key === "`") return this.applyWrap(e, "`");
      if (!e.shiftKey && k === "k") {
        e.preventDefault();
        e.stopPropagation();
        insertLinkInTextarea(ta);
        this.editorWrap!.dataset.value = ta.value;
        this.syncActiveCell();
        return;
      }
      if (!e.shiftKey && e.key === "Enter") {
        e.preventDefault();
        e.stopPropagation();
        this.syncActiveCell();
        this.exitTable("after", true);
        return;
      }
      return;
    }

    if (e.altKey) return;

    if (e.key === "Tab") {
      e.preventDefault();
      e.stopPropagation();
      this.syncActiveCell();
      let { row, col } = act;
      if (e.shiftKey) {
        if (--col < 0) {
          if (row === 0) col = 0;
          else (row--, (col = cols - 1));
        }
        this.openCell(row, col, "end");
      } else {
        if (++col >= cols) {
          col = 0;
          if (++row >= rows) {
            this.mutate((t) => tables.insertRow(t, t.rows.length), { row, col: 0 });
            return;
          }
        }
        this.openCell(row, col, "end");
      }
      return;
    }

    if (e.key === "Enter" && !e.shiftKey) {
      if (this.composing) return;
      e.preventDefault();
      e.stopPropagation();
      this.syncActiveCell();
      const { row, col } = act;
      const last = rows - 1;
      // On an empty last body row, drop it and exit onto a new line below.
      if (row === last && row > 0 && this.data.rows[row].every((s) => !s)) {
        const t = this.currentTable();
        if (t) {
          this.switching = true;
          this.closeCell();
          this.switching = false;
          t.rows.pop();
          const { text } = tables.formatTable(t);
          const after = t.prefix;
          this.view.dispatch({
            changes: { from: t.from, to: t.to, insert: text + "\n" + after },
            selection: { anchor: t.from + text.length + 1 + after.length },
            scrollIntoView: true,
            userEvent: "input.table",
          });
          this.view.focus();
        }
        return;
      }
      if (row === last) {
        this.mutate((t) => tables.insertRow(t, t.rows.length), { row: row + 1, col });
      } else {
        this.openCell(row + 1, col, "end");
      }
      return;
    }

    if (e.key === "Escape") {
      e.preventDefault();
      e.stopPropagation();
      this.syncActiveCell();
      this.exitTable("after", false);
      return;
    }

    if (e.shiftKey) return;

    const emptySel = ta.selectionStart === ta.selectionEnd;
    if (e.key === "ArrowLeft" && emptySel && ta.selectionStart === 0) {
      e.preventDefault();
      e.stopPropagation();
      this.syncActiveCell();
      if (act.col > 0) this.openCell(act.row, act.col - 1, "end");
      else if (act.row > 0) this.openCell(act.row - 1, cols - 1, "end");
      else this.exitTable("before", false);
      return;
    }

    if (e.key === "ArrowRight" && emptySel && ta.selectionEnd === ta.value.length) {
      e.preventDefault();
      e.stopPropagation();
      this.syncActiveCell();
      if (act.col < cols - 1) this.openCell(act.row, act.col + 1, "start");
      else if (act.row < rows - 1) this.openCell(act.row + 1, 0, "start");
      else this.exitTable("after", false);
      return;
    }

    if (e.key === "ArrowUp" && emptySel && (isSingleVisualLine(ta) || ta.selectionStart === 0)) {
      e.preventDefault();
      e.stopPropagation();
      this.syncActiveCell();
      if (act.row > 0) this.openCell(act.row - 1, act.col, "end");
      else this.exitTable("before", false);
      return;
    }

    if (e.key === "ArrowDown" && emptySel && (isSingleVisualLine(ta) || ta.selectionEnd === ta.value.length)) {
      e.preventDefault();
      e.stopPropagation();
      this.syncActiveCell();
      if (act.row < rows - 1) this.openCell(act.row + 1, act.col, "end");
      else this.exitTable("after", false);
      return;
    }
  }

  private applyWrap(e: KeyboardEvent, mark: string) {
    if (!this.textarea) return;
    e.preventDefault();
    e.stopPropagation();
    wrapTextarea(this.textarea, mark);
    this.editorWrap!.dataset.value = this.textarea.value;
    this.syncActiveCell();
  }

  private runHistory(fn: (v: EditorView) => boolean) {
    this.syncActiveCell();
    if (!fn(this.view)) return;
    if (!this.wrap.isConnected) {
      this.view.focus();
      return;
    }
    const t = this.currentTable();
    const head = this.view.state.selection.main.head;
    if (!t || head < t.from || head > t.to) {
      this.switching = true;
      this.closeCell();
      this.switching = false;
      this.view.focus();
      return;
    }
    const ref = tables.cellAt(this.view.state, t, head);
    if (!this.active || this.active.row !== ref.row || this.active.col !== ref.col) {
      this.openCell(ref.row, ref.col, "end");
    }
  }

  private exitTable(where: "before" | "after", createLine: boolean) {
    const t = this.currentTable();
    this.switching = true;
    this.closeCell();
    this.switching = false;
    if (!t) {
      this.view.focus();
      return;
    }
    const doc = this.view.state.doc;
    if (where === "before") {
      const first = doc.lineAt(t.from);
      const anchor = first.number > 1 ? doc.line(first.number - 1).to : 0;
      this.view.dispatch({ selection: { anchor }, scrollIntoView: true });
      this.view.focus();
    } else {
      const last = doc.lineAt(t.to);
      if (last.number < doc.lines) {
        this.view.dispatch({ selection: { anchor: doc.line(last.number + 1).from }, scrollIntoView: true });
        this.view.focus();
      } else if (createLine) {
        const after = t.prefix;
        this.view.dispatch({
          changes: { from: t.to, insert: "\n" + after },
          selection: { anchor: t.to + 1 + after.length },
          scrollIntoView: true,
          userEvent: "input.table",
        });
        this.view.focus();
      } else {
        this.view.dispatch({ selection: { anchor: t.to }, scrollIntoView: true });
        this.view.focus();
      }
    }
  }

  private buildMenu({ row, col }: tables.CellRef): MenuItem[] {
    const t = this.currentTable();
    if (!t) return [];
    const items: MenuItem[] = [];

    const cell = this.cellEl(row, col);
    if (cell?.querySelector("a")) {
      items.push({ label: "Edit cell", run: () => this.openCell(row, col, "end") });
    }

    const insStart = items.length;
    if (row > 0) items.push({ label: "Insert row above", run: () => this.mutate((tb) => tables.insertRow(tb, row), { row, col }) });
    items.push(
      { label: "Insert row below", run: () => this.mutate((tb) => tables.insertRow(tb, row + 1), { row: row + 1, col }) },
      { label: "Insert column left", run: () => this.mutate((tb) => tables.insertCol(tb, col), { row, col }) },
      { label: "Insert column right", run: () => this.mutate((tb) => tables.insertCol(tb, col + 1), { row, col: col + 1 }) },
    );
    if (insStart > 0) items[insStart].sep = true;

    const moves: MenuItem[] = [];
    if (row > 1) moves.push({ label: "Move row up", run: () => this.mutate((tb) => tables.moveRow(tb, row, -1), { row: row - 1, col }) });
    if (row > 0 && row < t.rows.length - 1)
      moves.push({ label: "Move row down", run: () => this.mutate((tb) => tables.moveRow(tb, row, 1), { row: row + 1, col }) });
    if (col > 0) moves.push({ label: "Move column left", run: () => this.mutate((tb) => tables.moveCol(tb, col, -1), { row, col: col - 1 }) });
    if (col < t.aligns.length - 1)
      moves.push({ label: "Move column right", run: () => this.mutate((tb) => tables.moveCol(tb, col, 1), { row, col: col + 1 }) });
    if (moves.length) {
      moves[0].sep = true;
      items.push(...moves);
    }

    const colOps: MenuItem[] = [];
    for (const a of ["left", "center", "right"] as const) {
      if (t.aligns[col] === a) continue;
      colOps.push({ label: "Align column " + a, run: () => this.mutate((tb) => (tb.aligns[col] = a)) });
    }
    if (t.rows.length > 2) {
      colOps.push(
        { label: "Sort column A → Z", run: () => this.mutate((tb) => tables.sortCol(tb, col, 1)) },
        { label: "Sort column Z → A", run: () => this.mutate((tb) => tables.sortCol(tb, col, -1)) },
      );
    }
    if (colOps.length) {
      colOps[0].sep = true;
      items.push(...colOps);
    }

    items.push({
      label: "Edit as Markdown",
      sep: true,
      run: () => {
        const cur = this.currentTable();
        if (!cur) return;
        this.switching = true;
        this.closeCell();
        this.switching = false;
        const anchor = cellDocPos(this.view.state, cur, row, col);
        this.view.dispatch({
          selection: { anchor },
          effects: setRawTable.of(cur.from),
          scrollIntoView: true,
        });
        this.view.focus();
      },
    });

    const delOps: MenuItem[] = [];
    if (row > 0) delOps.push({ label: "Delete row", danger: true, run: () => this.mutate((tb) => tables.deleteRow(tb, row)) });
    if (t.aligns.length > 1) delOps.push({ label: "Delete column", danger: true, run: () => this.mutate((tb) => tables.deleteCol(tb, col)) });
    delOps.push({
      label: "Delete table",
      danger: true,
      run: () => {
        const cur = this.currentTable();
        if (!cur) return;
        this.switching = true;
        this.closeCell();
        this.switching = false;
        const doc = this.view.state.doc;
        // Also swallow a trailing newline when removing the whole table.
        const to = cur.to < doc.length && doc.sliceString(cur.to, cur.to + 1) === "\n" ? cur.to + 1 : cur.to;
        this.view.dispatch({
          changes: { from: cur.from, to, insert: "" },
          selection: { anchor: cur.from },
          userEvent: "delete.table",
        });
        this.view.focus();
      },
    });
    if (delOps.length) {
      delOps[0].sep = true;
      items.push(...delOps);
    }

    return items;
  }

  /** Apply an update from CodeMirror without recreating the DOM or losing focus. */
  update(view: EditorView, src: string, path: string, host: LinkHost, filesVersion: number): boolean {
    this.view = view;
    this.host = host;
    this.heightKey = "t:" + src;

    if (this.selfSyncing) {
      this.path = path;
      this.filesVersion = filesVersion;
      return true;
    }

    const next = tables.parseTable(src);
    if (!next) return false;

    const forceRender = path !== this.path || filesVersion !== this.filesVersion;
    this.path = path;
    this.filesVersion = filesVersion;

    this.wrap.classList.toggle("cm-lp-table-quoted", next.prefix.includes(">"));

    // If active cell is now out of bounds, clear it before resizing DOM.
    if (this.active && (this.active.row >= next.rows.length || this.active.col >= next.aligns.length)) {
      this.active = null;
      this.textarea = null;
      this.editorWrap = null;
    }

    const cols = next.aligns.length;
    const bodyRows = next.rows.length - 1;

    // Resize header cells.
    let headTr = this.thead.rows[0];
    if (!headTr) {
      headTr = document.createElement("tr");
      this.thead.append(headTr);
    }
    while (headTr.cells.length < cols) headTr.append(document.createElement("th"));
    while (headTr.cells.length > cols) headTr.deleteCell(-1);

    // Resize body rows & cells.
    while (this.tbody.rows.length < bodyRows) {
      const tr = document.createElement("tr");
      for (let c = 0; c < cols; c++) tr.append(document.createElement("td"));
      this.tbody.append(tr);
    }
    while (this.tbody.rows.length > bodyRows) this.tbody.deleteRow(-1);
    for (let r = 0; r < bodyRows; r++) {
      const tr = this.tbody.rows[r];
      while (tr.cells.length < cols) tr.append(document.createElement("td"));
      while (tr.cells.length > cols) tr.deleteCell(-1);
    }

    // Update alignments and cell contents in place.
    for (let r = 0; r < next.rows.length; r++) {
      for (let c = 0; c < cols; c++) {
        const el = this.cellEl(r, c);
        if (!el) continue;
        el.style.textAlign = next.aligns[c] || "";
        const isAct = this.active?.row === r && this.active?.col === c && !!this.textarea;
        const val = next.rows[r][c] ?? "";
        if (isAct) {
          if (tables.encodeCell(this.textarea!.value) !== val) {
            const decoded = tables.decodeCell(val);
            this.textarea!.value = decoded;
            this.editorWrap!.dataset.value = decoded;
          }
        } else {
          const wasActive = el.classList.contains("cm-lp-cell-active");
          if (wasActive) el.classList.remove("cm-lp-cell-active");
          if (forceRender || wasActive || (this.data.rows[r]?.[c] ?? "") !== val || (val && !el.hasChildNodes())) {
            this.renderCell(el, val);
          }
        }
      }
    }

    this.data = next;
    return true;
  }

  destroy() {
    this.ro?.disconnect();
    this.ro = null;
    const hadFocus = !!this.textarea && document.activeElement === this.textarea;
    this.active = null;
    this.textarea = null;
    this.editorWrap = null;
    if (hadFocus) {
      queueMicrotask(() => {
        if (document.activeElement === document.body) this.view.focus();
      });
    }
  }
}

// ---------- CodeMirror widget ----------

export class TableWidget extends WidgetType {
  constructor(
    readonly src: string,
    readonly path: string,
    readonly host: LinkHost,
    readonly filesVersion: number,
  ) {
    super();
  }
  eq(o: TableWidget) {
    return o.src === this.src && o.path === this.path && o.filesVersion === this.filesVersion;
  }
  toDOM(view: EditorView) {
    const data = tables.parseTable(this.src) ?? { prefix: "", rows: [[""]], aligns: ["" as tables.Align] };
    const editor = new TableEditor(view, data, this.path, this.host, this.filesVersion, this.src);
    editors.set(editor.wrap, editor);
    return editor.wrap;
  }
  updateDOM(dom: HTMLElement, view: EditorView) {
    const editor = editors.get(dom);
    return editor ? editor.update(view, this.src, this.path, this.host, this.filesVersion) : false;
  }
  destroy(dom: HTMLElement) {
    const editor = editors.get(dom);
    editor?.destroy();
    editors.delete(dom);
  }
  get estimatedHeight() {
    return tableHeights.get("t:" + this.src) ?? 40 + 30 * this.src.split("\n").length;
  }
  ignoreEvent() {
    return true;
  }
}

// ---------- focusing a table widget & keyboard entry from adjacent lines ----------

function findTableEditor(view: EditorView, pos: number): TableEditor | null {
  const t = tables.tableAt(view.state, Math.min(pos, view.state.doc.length));
  if (!t) return null;
  for (const el of view.contentDOM.querySelectorAll<HTMLElement>(".cm-lp-table")) {
    const ed = editors.get(el);
    if (!ed) continue;
    try {
      const p = view.posAtDOM(el);
      if (p >= t.from && p <= t.to) return ed;
    } catch {}
  }
  return null;
}

/** Handles `focusTableCell` effects after CodeMirror renders the widget. */
export const tableFocusPlugin = ViewPlugin.fromClass(
  class {
    update(u: ViewUpdate) {
      let target: tables.TableFocus | null = null;
      for (const tr of u.transactions) {
        for (const e of tr.effects) {
          if (e.is(tables.focusTableCell)) target = e.value;
        }
      }
      if (!target) return;
      const focus = target;
      requestAnimationFrame(() => {
        const ed = findTableEditor(u.view, focus.pos);
        ed?.openCell(focus.row, focus.col, focus.at ?? "end");
      });
    }
  },
);

function enterRenderedTable(view: EditorView, t: tables.Table | null, row: number, col: number, at: "start" | "end") {
  if (!t || isRawTable(view.state, t.from, t.to)) return false;
  const ed = findTableEditor(view, t.from);
  if (ed) {
    ed.openCell(row, col, at);
    return true;
  }
  view.dispatch({ effects: tables.focusTableCell.of({ pos: t.from, row, col, at }) });
  return true;
}

/** Arrow into a rendered table from the lines immediately above or below it. */
export const tableNavKeymap = Prec.high(
  keymap.of([
    {
      key: "ArrowDown",
      run(view) {
        const sel = view.state.selection;
        if (sel.ranges.length > 1 || !sel.main.empty) return false;
        const doc = view.state.doc;
        const head = sel.main.head;
        const here = tables.tableAt(view.state, head);
        if (here && head === here.from) return enterRenderedTable(view, here, 0, 0, "end");
        const line = doc.lineAt(head);
        if (line.number >= doc.lines) return false;
        const next = tables.tableAt(view.state, doc.line(line.number + 1).from);
        if (!next) return false;
        const cur = view.coordsAtPos(head);
        const end = view.coordsAtPos(line.to);
        if (cur && end && Math.abs(cur.bottom - end.bottom) >= 4) return false;
        return enterRenderedTable(view, next, 0, 0, "end");
      },
    },
    {
      key: "ArrowUp",
      run(view) {
        const sel = view.state.selection;
        if (sel.ranges.length > 1 || !sel.main.empty) return false;
        const doc = view.state.doc;
        const head = sel.main.head;
        const here = tables.tableAt(view.state, head);
        if (here && head === here.to) return enterRenderedTable(view, here, here.rows.length - 1, 0, "end");
        const line = doc.lineAt(head);
        if (line.number <= 1) return false;
        const prev = tables.tableAt(view.state, doc.line(line.number - 1).from);
        if (!prev) return false;
        const cur = view.coordsAtPos(head);
        const start = view.coordsAtPos(line.from);
        if (cur && start && Math.abs(cur.top - start.top) >= 4) return false;
        return enterRenderedTable(view, prev, prev.rows.length - 1, 0, "end");
      },
    },
    {
      key: "ArrowRight",
      run(view) {
        const sel = view.state.selection;
        if (sel.ranges.length > 1 || !sel.main.empty) return false;
        const doc = view.state.doc;
        const head = sel.main.head;
        const here = tables.tableAt(view.state, head);
        if (here && head === here.from) return enterRenderedTable(view, here, 0, 0, "start");
        const line = doc.lineAt(head);
        if (head !== line.to || line.number >= doc.lines) return false;
        const next = tables.tableAt(view.state, doc.line(line.number + 1).from);
        return enterRenderedTable(view, next, 0, 0, "start");
      },
    },
    {
      key: "ArrowLeft",
      run(view) {
        const sel = view.state.selection;
        if (sel.ranges.length > 1 || !sel.main.empty) return false;
        const doc = view.state.doc;
        const head = sel.main.head;
        const here = tables.tableAt(view.state, head);
        if (here && head === here.to) {
          return enterRenderedTable(view, here, here.rows.length - 1, here.aligns.length - 1, "end");
        }
        const line = doc.lineAt(head);
        if (head !== line.from || line.number <= 1) return false;
        const prev = tables.tableAt(view.state, doc.line(line.number - 1).from);
        return prev ? enterRenderedTable(view, prev, prev.rows.length - 1, prev.aligns.length - 1, "end") : false;
      },
    },
  ]),
);

"""Read the text of a file someone sent on WhatsApp.

Run ONLY as a child process (`python -I doc_reader.py <path> <first_page> <last_page> <max_chars>`):
the files come from strangers, so the parent (media_tools.read_document) gives this process a wall
clock timeout and here it limits its own memory and CPU before any parser touches the file.
Prints one JSON object on stdout:

    {"kind": "pdf|docx|pptx|xlsx|text|zip|unknown", "pages": int|null, "first_page": int,
     "last_page": int, "text": str, "truncated": bool, "images": [base64 jpeg, ...], "note": str}

- The type comes from the file's first bytes (and, for zip files, its entries), never from the name.
- PDF pages with (almost) no text layer are scans or photos: up to MAX_RENDERED of them are rendered
  to JPEG so the caller can look at them.
- Zip based files (docx, pptx, xlsx) are refused when their entries unpack to more than MAX_UNZIPPED.
"""

from __future__ import annotations

import base64
import io
import json
import sys
import zipfile

MAX_PAGES_PER_CALL = 50
MAX_RENDERED = 4
SCAN_TEXT_CHARS = 25  # a page with fewer characters of text than this is treated as a scan
RENDER_LONG_SIDE = 1600
MAX_UNZIPPED = 200 * 1024 * 1024
XLSX_ROWS = 200
XLSX_COLS = 30
TEXT_EXTS = {"txt", "md", "csv", "tsv", "json", "log", "html", "htm", "xml", "vcf", "ics"}


def _limit_self() -> None:
    try:
        import resource

        resource.setrlimit(resource.RLIMIT_AS, (1536 * 1024 * 1024, 1536 * 1024 * 1024))
        resource.setrlimit(resource.RLIMIT_CPU, (40, 40))
        resource.setrlimit(resource.RLIMIT_FSIZE, (0, 0))  # never write files
    except (ImportError, ValueError, OSError):
        pass  # Windows has no `resource` module: the parent's timeout still applies


def sniff(head: bytes, names: list[str] | None, filename: str) -> str:
    if head.startswith(b"%PDF"):
        return "pdf"
    if head.startswith(b"PK\x03\x04"):
        n = set(names or [])
        if "word/document.xml" in n:
            return "docx"
        if "ppt/presentation.xml" in n:
            return "pptx"
        if "xl/workbook.xml" in n:
            return "xlsx"
        return "zip"
    ext = filename.rsplit(".", 1)[-1].lower() if "." in filename else ""
    if ext in TEXT_EXTS and b"\x00" not in head:
        return "text"
    return "unknown"


def _cap(parts: list[str], max_chars: int) -> tuple[str, bool]:
    text = "\n".join(p for p in parts if p).strip()
    if len(text) <= max_chars:
        return text, False
    return text[:max_chars].rstrip() + "\n[... cut here: ask for later pages or a smaller range ...]", True


def _jpeg(pil_image) -> str:
    img = pil_image.convert("RGB")
    w, h = img.size
    scale = min(1.0, RENDER_LONG_SIDE / max(w, h))
    if scale < 1.0:
        img = img.resize((int(w * scale), int(h * scale)))
    buf = io.BytesIO()
    img.save(buf, format="JPEG", quality=70)
    return base64.b64encode(buf.getvalue()).decode("ascii")


def read_pdf(path: str, first: int, last: int, max_chars: int) -> dict:
    import pypdfium2 as pdfium

    pdf = pdfium.PdfDocument(path)
    total = len(pdf)
    first = max(1, min(first, total or 1))
    last = max(first, min(last, total, first + MAX_PAGES_PER_CALL - 1))
    parts, images, scans = [], [], 0
    for i in range(first - 1, last):
        page = pdf[i]
        textpage = page.get_textpage()
        text = (textpage.get_text_range() or "").replace("\r\n", "\n").strip()
        textpage.close()
        if len(text) < SCAN_TEXT_CHARS:
            scans += 1
            if len(images) < MAX_RENDERED:
                images.append(_jpeg(page.render(scale=2).to_pil()))
                parts.append(f"--- page {i + 1} (scan, see picture {len(images)}) ---")
            else:
                parts.append(f"--- page {i + 1} (scan, not rendered: ask for this page on its own) ---")
        else:
            parts.append(f"--- page {i + 1} ---\n{text}")
        page.close()
    pdf.close()
    text, truncated = _cap(parts, max_chars)
    note = f"{scans} scanned page(s) in this range" if scans else ""
    return {"kind": "pdf", "pages": total, "first_page": first, "last_page": last, "text": text,
            "truncated": truncated or last < total, "images": images, "note": note}


def read_docx(path: str, max_chars: int) -> dict:
    import docx

    d = docx.Document(path)
    parts = [p.text for p in d.paragraphs]
    for t in d.tables:
        for row in t.rows:
            parts.append(" | ".join(c.text.strip() for c in row.cells))
    text, truncated = _cap(parts, max_chars)
    return {"kind": "docx", "pages": None, "text": text, "truncated": truncated, "images": [], "note": ""}


def read_pptx(path: str, first: int, last: int, max_chars: int) -> dict:
    from pptx import Presentation

    pres = Presentation(path)
    slides = list(pres.slides)
    total = len(slides)
    first = max(1, min(first, total or 1))
    last = max(first, min(last, total, first + MAX_PAGES_PER_CALL - 1))
    parts = []
    for n in range(first, last + 1):
        lines = [f"--- slide {n} ---"]
        for shape in slides[n - 1].shapes:
            if getattr(shape, "has_text_frame", False) and shape.text_frame.text.strip():
                lines.append(shape.text_frame.text.strip())
            if getattr(shape, "has_table", False):
                for row in shape.table.rows:
                    lines.append(" | ".join(c.text.strip() for c in row.cells))
        parts.append("\n".join(lines))
    text, truncated = _cap(parts, max_chars)
    return {"kind": "pptx", "pages": total, "first_page": first, "last_page": last, "text": text,
            "truncated": truncated or last < total, "images": [], "note": ""}


def read_xlsx(path: str, max_chars: int) -> dict:
    import openpyxl

    wb = openpyxl.load_workbook(path, read_only=True, data_only=True)
    parts, cut = [], False
    for ws in wb.worksheets:
        parts.append(f"--- sheet {ws.title} ---")
        for r, row in enumerate(ws.iter_rows(max_col=XLSX_COLS, values_only=True)):
            if r >= XLSX_ROWS:
                parts.append(f"[... more rows: only the first {XLSX_ROWS} are shown ...]")
                cut = True
                break
            if any(v is not None for v in row):
                parts.append("\t".join("" if v is None else str(v) for v in row))
    wb.close()
    text, truncated = _cap(parts, max_chars)
    return {"kind": "xlsx", "pages": len(parts), "text": text, "truncated": truncated or cut, "images": [], "note": ""}


def read_text(path: str, max_chars: int) -> dict:
    with open(path, "rb") as f:
        raw = f.read(max_chars * 4 + 1)
    text, truncated = _cap([raw.decode("utf-8", errors="replace")], max_chars)
    return {"kind": "text", "pages": None, "text": text, "truncated": truncated, "images": [], "note": ""}


def read(path: str, first: int, last: int, max_chars: int, filename: str = "") -> dict:
    with open(path, "rb") as f:
        head = f.read(8)
    names = None
    if head.startswith(b"PK\x03\x04"):
        try:
            with zipfile.ZipFile(path) as z:
                infos = z.infolist()
                names = [i.filename for i in infos]
                if sum(i.file_size for i in infos) > MAX_UNZIPPED:
                    return {"kind": "zip", "text": "", "images": [], "truncated": False,
                            "note": "refused: this file unpacks to more than 200 MB"}
        except zipfile.BadZipFile:
            names = []
    kind = sniff(head, names, filename or path)
    if kind == "pdf":
        return read_pdf(path, first, last, max_chars)
    if kind == "docx":
        return read_docx(path, max_chars)
    if kind == "pptx":
        return read_pptx(path, first, last, max_chars)
    if kind == "xlsx":
        return read_xlsx(path, max_chars)
    if kind == "text":
        return read_text(path, max_chars)
    note = "a zip archive: not opened" if kind == "zip" else "this file type cannot be read as text"
    return {"kind": kind, "text": "", "images": [], "truncated": False, "note": note}


def main(argv: list[str]) -> int:
    _limit_self()
    path, first, last, max_chars = argv[1], int(argv[2]), int(argv[3]), int(argv[4])
    filename = argv[5] if len(argv) > 5 else path
    try:
        result = read(path, first, last, max_chars, filename)
    except Exception as exc:  # a broken or hostile file: report the kind of failure, never a traceback
        result = {"kind": "error", "text": "", "images": [], "truncated": False,
                  "note": f"could not read this file ({type(exc).__name__})"}
    sys.stdout.write(json.dumps(result))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))

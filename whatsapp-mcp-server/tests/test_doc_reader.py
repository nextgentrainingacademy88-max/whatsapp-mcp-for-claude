"""Tests for doc_reader.py (reading files people send on WhatsApp).

The parser tests need pypdfium2, python-docx, python-pptx, openpyxl and Pillow (installed with `uv sync`);
they are skipped where those packages are missing.
"""

from __future__ import annotations

import io
import json
import subprocess
import sys
import tempfile
import unittest
import zipfile
from pathlib import Path

HERE = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(HERE))

import doc_reader as dr  # noqa: E402

# Checked the way the server runs the reader (python -I), which hides user site-packages.
HAVE_PARSERS = subprocess.run(
    [sys.executable, "-I", "-c", "import pypdfium2, docx, pptx, openpyxl, PIL"], capture_output=True
).returncode == 0


def _text_pdf(text: str) -> bytes:
    """A minimal one-page PDF with a real text layer."""
    stream = f"BT /F1 24 Tf 72 700 Td ({text}) Tj ET".encode()
    objs = [
        b"<< /Type /Catalog /Pages 2 0 R >>",
        b"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
        b"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
        b"<< /Length " + str(len(stream)).encode() + b" >>\nstream\n" + stream + b"\nendstream",
        b"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
    ]
    out = io.BytesIO()
    out.write(b"%PDF-1.4\n")
    offsets = []
    for i, body in enumerate(objs, 1):
        offsets.append(out.tell())
        out.write(f"{i} 0 obj\n".encode() + body + b"\nendobj\n")
    xref = out.tell()
    out.write(f"xref\n0 {len(objs) + 1}\n0000000000 65535 f \n".encode())
    for off in offsets:
        out.write(f"{off:010d} 00000 n \n".encode())
    out.write(f"trailer\n<< /Size {len(objs) + 1} /Root 1 0 R >>\nstartxref\n{xref}\n%%EOF\n".encode())
    return out.getvalue()


class TestSniff(unittest.TestCase):
    def test_types_come_from_bytes_not_names(self) -> None:
        self.assertEqual(dr.sniff(b"%PDF-1.7", None, "invoice.docx"), "pdf")
        self.assertEqual(dr.sniff(b"PK\x03\x04", ["word/document.xml"], "x.pdf"), "docx")
        self.assertEqual(dr.sniff(b"PK\x03\x04", ["ppt/presentation.xml"], "x"), "pptx")
        self.assertEqual(dr.sniff(b"PK\x03\x04", ["xl/workbook.xml"], "x"), "xlsx")
        self.assertEqual(dr.sniff(b"PK\x03\x04", ["SKILL.md"], "a.skill"), "zip")
        self.assertEqual(dr.sniff(b"# Notes\n", None, "notes.md"), "text")
        self.assertEqual(dr.sniff(b"\x00\x01binary", None, "notes.txt"), "unknown")
        self.assertEqual(dr.sniff(b"\x1aE\xdf\xa3", None, "clip.mkv"), "unknown")

    def test_zip_bomb_is_refused(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            path = Path(d) / "big.docx"
            with zipfile.ZipFile(path, "w", zipfile.ZIP_DEFLATED) as z:
                z.writestr("word/document.xml", b"0" * (dr.MAX_UNZIPPED + 1))
            out = dr.read(str(path), 1, 30, 1000)
            self.assertIn("refused", out["note"])
            self.assertEqual(out["text"], "")

    def test_cap(self) -> None:
        text, cut = dr._cap(["a" * 50], 10)
        self.assertTrue(cut)
        self.assertTrue(text.startswith("a" * 10))
        self.assertEqual(dr._cap(["hi", "", "there"], 100), ("hi\nthere", False))


@unittest.skipUnless(HAVE_PARSERS, "document parsers are not installed here")
class TestParsers(unittest.TestCase):
    def setUp(self) -> None:
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.d = Path(self.dir.name)

    def run_child(self, path: Path, first: int = 1, last: int = 30, max_chars: int = 40000) -> dict:
        """The same call media_tools.read_document makes."""
        out = subprocess.run(
            [sys.executable, "-I", str(HERE / "doc_reader.py"), str(path), str(first), str(last), str(max_chars), path.name],
            capture_output=True, timeout=60, check=True,
        )
        return json.loads(out.stdout)

    def test_text_pdf(self) -> None:
        path = self.d / "quote.pdf"
        path.write_bytes(_text_pdf("Quotation RM 1688 for Acme"))
        out = self.run_child(path)
        self.assertEqual(out["kind"], "pdf")
        self.assertEqual(out["pages"], 1)
        self.assertIn("Quotation RM 1688", out["text"])
        self.assertEqual(out["images"], [])

    def test_scanned_pdf_comes_back_as_picture(self) -> None:
        from PIL import Image

        path = self.d / "receipt.pdf"
        Image.new("RGB", (800, 1100), "white").save(path)  # an image-only PDF, like a phone scan
        out = self.run_child(path)
        self.assertEqual(out["kind"], "pdf")
        self.assertEqual(len(out["images"]), 1)
        self.assertIn("scan", out["text"])
        self.assertIn("1 scanned page", out["note"])

    def test_docx(self) -> None:
        import docx

        path = self.d / "brief.pdf"  # wrong name on purpose: the type comes from the bytes
        d = docx.Document()
        d.add_paragraph("Training brief for 20 staff")
        t = d.add_table(rows=1, cols=2)
        t.rows[0].cells[0].text, t.rows[0].cells[1].text = "Date", "5 Dec"
        d.save(path)
        out = self.run_child(path)
        self.assertEqual(out["kind"], "docx")
        self.assertIn("Training brief for 20 staff", out["text"])
        self.assertIn("Date | 5 Dec", out["text"])

    def test_pptx_pages(self) -> None:
        from pptx import Presentation

        path = self.d / "deck.pptx"
        pres = Presentation()
        for n in range(1, 4):
            slide = pres.slides.add_slide(pres.slide_layouts[1])
            slide.shapes.title.text = f"Slide title {n}"
        pres.save(path)
        out = self.run_child(path, 2, 2)
        self.assertEqual(out["kind"], "pptx")
        self.assertEqual(out["pages"], 3)
        self.assertIn("Slide title 2", out["text"])
        self.assertNotIn("Slide title 1", out["text"])
        self.assertTrue(out["truncated"])

    def test_xlsx(self) -> None:
        import openpyxl

        path = self.d / "list.xlsx"
        wb = openpyxl.Workbook()
        wb.active.append(["Name", "Seats"])
        wb.active.append(["Acme", 12])
        wb.save(path)
        out = self.run_child(path)
        self.assertEqual(out["kind"], "xlsx")
        self.assertIn("Acme\t12", out["text"])

    def test_broken_file_reports_without_traceback(self) -> None:
        path = self.d / "broken.pdf"
        path.write_bytes(b"%PDF-1.4\nthis is not really a pdf")
        out = self.run_child(path)
        self.assertEqual(out["kind"], "error")
        self.assertNotIn("Traceback", out["note"])


if __name__ == "__main__":
    unittest.main()

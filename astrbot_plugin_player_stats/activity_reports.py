"""Render AI-authored Markdown reports into clean HTML or PDF documents."""

from dataclasses import dataclass
from html import escape
import re

_HEADING_RE = re.compile(r"^(#{1,3})\s+(.+?)\s*$")
_HR_RE = re.compile(r"^\s*(?:-{3,}|\*{3,}|_{3,})\s*$")
_UL_RE = re.compile(r"^\s*[-*+]\s+(.+)$")
_OL_RE = re.compile(r"^\s*\d+[.)]\s+(.+)$")
_TABLE_SEP_RE = re.compile(r"^\s*\|?(?:\s*:?-{2,}:?\s*\|)+\s*:?-{2,}:?\s*\|?\s*$")
_BOLD_RE = re.compile(r"\*\*(.+?)\*\*")
_ITALIC_RE = re.compile(r"(?<!\*)\*(?!\*)(.+?)(?<!\*)\*(?!\*)")
_CODE_RE = re.compile(r"`([^`]+)`")


@dataclass(frozen=True)
class _Block:
    kind: str  # heading, hr, quote, ul, ol, table, paragraph
    level: int = 0
    text: str = ""
    items: tuple[str, ...] = ()
    rows: tuple[tuple[str, ...], ...] = ()


def _split_table_row(line: str) -> tuple[str, ...]:
    trimmed = line.strip()
    if trimmed.startswith("|"):
        trimmed = trimmed[1:]
    if trimmed.endswith("|"):
        trimmed = trimmed[:-1]
    return tuple(cell.strip() for cell in trimmed.split("|"))


def _parse_markdown(markdown_text: str) -> list[_Block]:
    lines = (markdown_text or "").replace("\r\n", "\n").split("\n")
    blocks: list[_Block] = []
    i = 0
    n = len(lines)

    while i < n:
        line = lines[i]
        stripped = line.strip()
        if not stripped:
            i += 1
            continue

        if _HR_RE.match(line):
            blocks.append(_Block(kind="hr"))
            i += 1
            continue

        if m := _HEADING_RE.match(stripped):
            blocks.append(_Block(kind="heading", level=len(m.group(1)), text=m.group(2)))
            i += 1
            continue

        if stripped.startswith(">"):
            quote_lines = []
            while i < n and lines[i].strip().startswith(">"):
                quote_lines.append(lines[i].strip().lstrip(">").strip())
                i += 1
            blocks.append(_Block(kind="quote", text=" ".join(quote_lines)))
            continue

        if "|" in stripped and i + 1 < n and _TABLE_SEP_RE.match(lines[i + 1]):
            header = _split_table_row(stripped)
            i += 2
            table_rows = [header]
            while i < n and "|" in lines[i] and lines[i].strip():
                row = _split_table_row(lines[i])
                if len(row) < len(header):
                    row = row + ("",) * (len(header) - len(row))
                elif len(row) > len(header):
                    row = row[: len(header)]
                table_rows.append(row)
                i += 1
            blocks.append(_Block(kind="table", rows=tuple(table_rows)))
            continue

        if _UL_RE.match(line):
            items = []
            while i < n and (m := _UL_RE.match(lines[i])):
                items.append(m.group(1).strip())
                i += 1
            blocks.append(_Block(kind="ul", items=tuple(items)))
            continue

        if _OL_RE.match(line):
            items = []
            while i < n and (m := _OL_RE.match(lines[i])):
                items.append(m.group(1).strip())
                i += 1
            blocks.append(_Block(kind="ol", items=tuple(items)))
            continue

        para_lines = []
        while i < n:
            cur = lines[i].strip()
            if (
                not cur
                or _HR_RE.match(lines[i])
                or _HEADING_RE.match(cur)
                or cur.startswith(">")
                or _UL_RE.match(lines[i])
                or _OL_RE.match(lines[i])
                or ("|" in cur and i + 1 < n and _TABLE_SEP_RE.match(lines[i + 1]))
            ):
                break
            para_lines.append(cur)
            i += 1
        if para_lines:
            blocks.append(_Block(kind="paragraph", text=" ".join(para_lines)))

    return blocks


def _render_inline(text: str, *, for_pdf: bool = False) -> str:
    escaped = escape(text)
    if for_pdf:
        escaped = _CODE_RE.sub(r'<font color="#1e40af">\1</font>', escaped)
        escaped = _BOLD_RE.sub(r"<b>\1</b>", escaped)
        escaped = _ITALIC_RE.sub(r"<i>\1</i>", escaped)
    else:
        escaped = _CODE_RE.sub(r"<code>\1</code>", escaped)
        escaped = _BOLD_RE.sub(r"<strong>\1</strong>", escaped)
        escaped = _ITALIC_RE.sub(r"<em>\1</em>", escaped)
    return escaped


def _render_html(path, blocks: list[_Block], title: str) -> None:
    parts: list[str] = []
    for block in blocks:
        if block.kind == "heading":
            tag = f"h{min(max(block.level, 1), 3)}"
            parts.append(f"<{tag}>{_render_inline(block.text)}</{tag}>")
        elif block.kind == "hr":
            parts.append("<hr>")
        elif block.kind == "quote":
            parts.append(f"<blockquote>{_render_inline(block.text)}</blockquote>")
        elif block.kind == "paragraph":
            parts.append(f"<p>{_render_inline(block.text)}</p>")
        elif block.kind in ("ul", "ol"):
            tag = block.kind
            lis = "".join(f"<li>{_render_inline(item)}</li>" for item in block.items)
            parts.append(f"<{tag}>{lis}</{tag}>")
        elif block.kind == "table" and block.rows:
            ths = "".join(f"<th>{_render_inline(cell)}</th>" for cell in block.rows[0])
            trs = "".join(
                "<tr>" + "".join(f"<td>{_render_inline(cell)}</td>" for cell in row) + "</tr>"
                for row in block.rows[1:]
            )
            parts.append(f"<table><thead><tr>{ths}</tr></thead><tbody>{trs}</tbody></table>")

    body = "\n".join(parts)
    html_doc = (
        '<!doctype html><html lang="zh-CN"><head><meta charset="utf-8">'
        '<meta name="viewport" content="width=device-width,initial-scale=1">'
        f"<title>{escape(title)}</title><style>"
        "body{margin:0;padding:24px 14px;background:#f3f6fa;color:#1f2937;"
        'font:15px/1.7 -apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif}'
        ".card{max-width:820px;margin:0 auto;background:#fff;border-radius:14px;"
        "padding:28px 32px;box-shadow:0 8px 28px rgba(15,23,42,.07);border:1px solid #e5e7eb}"
        "h1{margin:0 0 16px;font-size:1.65em;color:#0f172a;padding-bottom:10px;border-bottom:2px solid #e2e8f0}"
        "h2{margin:22px 0 10px;font-size:1.22em;color:#1e3a8a}"
        "h3{margin:16px 0 8px;font-size:1.05em;color:#334155}"
        "p{margin:8px 0}ul,ol{margin:8px 0;padding-left:22px}li{margin:4px 0}"
        "blockquote{margin:12px 0;padding:10px 14px;background:#eff6ff;border-left:4px solid #3b82f6;border-radius:6px;color:#1e40af}"
        "code{padding:2px 6px;background:#f1f5f9;border-radius:5px;font-size:.9em;color:#1e40af}"
        "hr{border:none;border-top:1px solid #e5e7eb;margin:18px 0}"
        "table{width:100%;border-collapse:collapse;margin:14px 0;font-size:.94em;overflow:hidden;border-radius:8px;border:1px solid #e2e8f0}"
        "th{background:#eff6ff;color:#1e3a8a;font-weight:600;text-align:left;padding:10px 12px;border-bottom:1px solid #cbd5e1}"
        "td{padding:9px 12px;border-bottom:1px solid #f1f5f9}tr:nth-child(even) td{background:#f8fafc}"
        "@media(max-width:600px){.card{padding:20px 16px}}"
        f'</style></head><body><main class="card"><h1>{escape(title)}</h1>{body}</main></body></html>'
    )
    path.write_text(html_doc, encoding="utf-8")


def _render_pdf(path, blocks: list[_Block], title: str) -> None:
    from reportlab.lib import colors
    from reportlab.lib.pagesizes import A4
    from reportlab.lib.styles import ParagraphStyle
    from reportlab.lib.units import mm
    from reportlab.pdfbase import pdfmetrics
    from reportlab.pdfbase.cidfonts import UnicodeCIDFont
    from reportlab.platypus import HRFlowable, Paragraph, SimpleDocTemplate, Spacer, Table, TableStyle

    font = "STSong-Light"
    pdfmetrics.registerFont(UnicodeCIDFont(font))

    margin = 18 * mm
    doc = SimpleDocTemplate(
        str(path),
        pagesize=A4,
        title=title,
        leftMargin=margin,
        rightMargin=margin,
        topMargin=margin,
        bottomMargin=margin,
    )

    styles = {
        "title": ParagraphStyle("Title", fontName=font, fontSize=18, leading=25, textColor=colors.HexColor("#0f172a"), spaceAfter=6),
        "h1": ParagraphStyle("H1", fontName=font, fontSize=14, leading=20, textColor=colors.HexColor("#0f172a"), spaceBefore=10, spaceAfter=4),
        "h2": ParagraphStyle("H2", fontName=font, fontSize=12, leading=18, textColor=colors.HexColor("#1e3a8a"), spaceBefore=8, spaceAfter=3),
        "h3": ParagraphStyle("H3", fontName=font, fontSize=10.5, leading=16, textColor=colors.HexColor("#334155"), spaceBefore=6, spaceAfter=2),
        "body": ParagraphStyle("Body", fontName=font, fontSize=10, leading=15, textColor=colors.HexColor("#1f2937"), spaceAfter=4),
        "quote": ParagraphStyle(
            "Quote", fontName=font, fontSize=9.5, leading=14,
            textColor=colors.HexColor("#1e40af"), backColor=colors.HexColor("#eff6ff"),
            leftIndent=8, rightIndent=8, spaceBefore=4, spaceAfter=6, borderPadding=6,
        ),
        "th": ParagraphStyle("TH", fontName=font, fontSize=9.5, leading=13, textColor=colors.HexColor("#1e3a8a")),
        "td": ParagraphStyle("TD", fontName=font, fontSize=9.5, leading=13, textColor=colors.HexColor("#1f2937")),
    }

    story = [
        Paragraph(escape(title), styles["title"]),
        HRFlowable(width="100%", thickness=1.2, color=colors.HexColor("#cbd5e1"), spaceAfter=10),
    ]

    for block in blocks:
        if block.kind == "heading":
            key = f"h{min(max(block.level, 1), 3)}"
            story.append(Paragraph(_render_inline(block.text, for_pdf=True), styles[key]))
        elif block.kind == "hr":
            story.append(HRFlowable(width="100%", thickness=0.6, color=colors.HexColor("#e2e8f0"), spaceBefore=6, spaceAfter=6))
        elif block.kind == "quote":
            story.append(Paragraph(_render_inline(block.text, for_pdf=True), styles["quote"]))
        elif block.kind == "paragraph":
            story.append(Paragraph(_render_inline(block.text, for_pdf=True), styles["body"]))
        elif block.kind == "ul":
            for item in block.items:
                story.append(Paragraph(f"• {_render_inline(item, for_pdf=True)}", styles["body"]))
        elif block.kind == "ol":
            for idx, item in enumerate(block.items, start=1):
                story.append(Paragraph(f"{idx}. {_render_inline(item, for_pdf=True)}", styles["body"]))
        elif block.kind == "table" and block.rows:
            cols = max(len(block.rows[0]), 1)
            col_width = doc.width / cols
            table_data = [
                [Paragraph(_render_inline(c, for_pdf=True), styles["th"]) for c in block.rows[0]],
                *[
                    [Paragraph(_render_inline(c, for_pdf=True), styles["td"]) for c in row]
                    for row in block.rows[1:]
                ],
            ]
            table = Table(table_data, colWidths=[col_width] * cols, repeatRows=1)
            table.setStyle(TableStyle([
                ("FONTNAME", (0, 0), (-1, -1), font),
                ("BACKGROUND", (0, 0), (-1, 0), colors.HexColor("#eff6ff")),
                ("ROWBACKGROUNDS", (0, 1), (-1, -1), [colors.white, colors.HexColor("#f8fafc")]),
                ("GRID", (0, 0), (-1, -1), 0.4, colors.HexColor("#e2e8f0")),
                ("TOPPADDING", (0, 0), (-1, -1), 5),
                ("BOTTOMPADDING", (0, 0), (-1, -1), 5),
                ("LEFTPADDING", (0, 0), (-1, -1), 6),
                ("RIGHTPADDING", (0, 0), (-1, -1), 6),
                ("VALIGN", (0, 0), (-1, -1), "TOP"),
            ]))
            story.append(Spacer(1, 4))
            story.append(table)
            story.append(Spacer(1, 6))

    doc.build(story)


def render_markdown_report(path, content: str, title: str, report_format: str) -> None:
    clean_title = (title or "").strip()[:80] or "玩家活动报告"
    blocks = _parse_markdown(content)
    if report_format == "html":
        _render_html(path, blocks, clean_title)
        return
    _render_pdf(path, blocks, clean_title)

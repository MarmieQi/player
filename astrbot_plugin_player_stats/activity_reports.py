"""Render verified activity data with a shared table representation."""

from html import escape

from .server_names import server_label

COVERAGE = {"complete": "已归档", "partial": "数据不完整或当天仍在记录", "unavailable": "数据不可用"}
SOURCES = {"imported": "已归档", "live": "当天快照", "missing": "数据缺失"}


def _rows(result):
    rows = []
    for server in result["servers"]:
        name = server_label(server["serverId"])
        for day in server.get("days", []):
            counts = day["counts"] or {}
            rows.append((name, day["date"], counts.get("broken", "—"),
                         counts.get("placed", "—"), SOURCES[day["source"]]))
        counts = server["counts"] or {}
        status = COVERAGE[server["coverage"]]
        if result.get("scope") == "all" and server.get("archivedDays"):
            status = f'{server["archiveFromDate"]} 至 {server["archiveToDate"]} 已归档 {server["archivedDays"]} 天'
            if server.get("archiveMissingDays"):
                status += f'，档案中间缺 {server["archiveMissingDays"]} 天'
        rows.append((name, "区间合计", counts.get("broken", "—"), counts.get("placed", "—"), status))
    return rows


def render_report(path, result, title, report_format):
    title = title.strip()[:80] or "玩家活动报告"
    subtitle = (f'{result["playerId"]}  ·  {result["fromDate"]} 至 {result["toDate"]}'
                f'  ·  {result["timezone"]}')
    if result.get("scope") == "all":
        subtitle += "  ·  全部已归档和可用当天数据"
    header = ("服务器", "日期", "破坏", "放置", "数据状态")
    rows = _rows(result)
    peak = max((value for row in rows if row[1] != "区间合计"
                for value in row[2:4] if isinstance(value, int)), default=1) or 1
    if report_format == "html":
        def cell(value, color=None):
            if color and isinstance(value, int):
                return f'<td>{value}<div class="bar" style="width:{value / peak:.0%};background:{color}"></div></td>'
            return f"<td>{escape(str(value))}</td>"
        cells = "".join(
            "<tr>" + "".join(cell(value, ("#346f9e" if index == 2 else "#407e61")
                                if index in (2, 3) and row[1] != "区间合计" else None)
                             for index, value in enumerate(row)) + "</tr>"
            for row in rows
        )
        headings = "".join(f"<th>{column}</th>" for column in header)
        path.write_text(
            '<!doctype html><html lang="zh-CN"><meta charset="utf-8">'
            f'<title>{escape(title)}</title><style>'
            'body{font:16px system-ui,sans-serif;margin:2em auto;padding:0 1em;max-width:55em}'
            'table{width:100%;border-collapse:collapse}td,th{padding:.6em;border-bottom:1px solid #ddd;text-align:left}.bar{height:.25em;margin-top:.25em}'
            f'</style><h1>{escape(title)}</h1><p>{escape(subtitle)}</p>'
            f'<table><thead><tr>{headings}</tr></thead><tbody>{cells}</tbody></table></html>',
            encoding="utf-8",
        )
        return

    from reportlab.graphics.shapes import Drawing, Rect, String
    from reportlab.lib import colors
    from reportlab.lib.pagesizes import A4
    from reportlab.lib.styles import ParagraphStyle
    from reportlab.pdfbase import pdfmetrics
    from reportlab.pdfbase.cidfonts import UnicodeCIDFont
    from reportlab.platypus import Paragraph, SimpleDocTemplate, Spacer, Table

    font = "STSong-Light"
    pdfmetrics.registerFont(UnicodeCIDFont(font))
    def pdf_cell(value, color):
        if not isinstance(value, int):
            return value
        drawing = Drawing(40, 18)
        drawing.add(String(0, 7, str(value), fontName=font, fontSize=9))
        if value:
            drawing.add(Rect(0, 1, 40 * value / peak, 3, fillColor=colors.HexColor(color), strokeWidth=0))
        return drawing

    pdf_rows = [row if row[1] == "区间合计" else
                (*row[:2], pdf_cell(row[2], "#346f9e"), pdf_cell(row[3], "#407e61"), row[4])
                for row in rows]
    normal = ParagraphStyle("Body", fontName=font, fontSize=10, leading=15)
    pdf_rows = [(*row[:-1], Paragraph(escape(row[-1]), normal)) for row in pdf_rows]
    table = Table([header, *pdf_rows], colWidths=[65, 90, 55, 55, 205], repeatRows=1)
    table.setStyle([
        ("FONTNAME", (0, 0), (-1, -1), font),
        ("BACKGROUND", (0, 0), (-1, 0), colors.HexColor("#e0edf2")),
        ("LINEBELOW", (0, 0), (-1, -1), 0.25, colors.lightgrey),
    ])
    heading = ParagraphStyle("Heading", parent=normal, fontSize=18, leading=24)
    SimpleDocTemplate(str(path), pagesize=A4, title=title).build([
        Paragraph(escape(title), heading),
        Paragraph(escape(subtitle), normal), Spacer(1, 12), table,
    ])

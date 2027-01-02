import React, { useMemo } from "react";
import { Box } from "@mui/material";
import { AgGridReact } from "ag-grid-react";

const NAV_SUBSECTION_ROW_BG = "#0f141c";
const DETAIL_HEADER_BG = "#123a5a";

export default function GridDetailRow({ rowData, columnDefs, theme, context, onCellContextMenu }) {
  const defaultColDef = useMemo(() => ({
    sortable: false,
    filter: false,
    resizable: true,
    suppressHeaderMenuButton: true,
    suppressHeaderContextMenu: true,
  }), []);

  return (
    <Box
      sx={{
        width: "100%",
        height: "100%",
        px: 0,
        py: 0,
        overflow: "hidden",
        "@keyframes detailGridSlideDown": {
          "0%": { opacity: 0, transform: "translateY(-12px)", clipPath: "inset(0 0 100% 0)" },
          "100%": { opacity: 1, transform: "translateY(0)", clipPath: "inset(0 0 0 0)" },
        },
      }}
    >
      <Box
        sx={{
          width: "100%",
          height: "100%",
          minWidth: 0,
          borderRadius: 0,
          border: "none",
          background: NAV_SUBSECTION_ROW_BG,
          boxShadow: "none",
          overflow: "hidden",
          transformOrigin: "top center",
          animation: "detailGridSlideDown 180ms ease-out",
          willChange: "transform, opacity, clip-path",
        }}
      >
        <Box
          className={theme.themeName || "ag-theme-quartz"}
          sx={{
            height: "100%",
            minHeight: 0,
            "--ag-font-family": '"IBM Plex Sans", "Helvetica Neue", Arial, sans-serif',
            "--ag-icon-font-family": '"Quartz Regular"',
            "& .ag-root-wrapper": {
              border: "none",
              borderRadius: 0,
              background: NAV_SUBSECTION_ROW_BG,
            },
            "& .ag-header": {
              minHeight: "32px !important",
              backgroundColor: DETAIL_HEADER_BG,
              borderBottom: "1px solid rgba(125,211,252,0.22)",
            },
            "& .ag-header-cell-label": {
              color: "#e2e8f0",
              fontSize: "0.68rem",
              fontWeight: 900,
              letterSpacing: "0.03em",
              textTransform: "uppercase",
            },
            "& .ag-header-cell-resize::after": {
              backgroundColor: "rgba(226,232,240,0.26)",
            },
            "& .ag-row, & .ag-row-even, & .ag-row-odd": {
              color: "rgba(148,163,184,0.72)",
              borderColor: "rgba(255,255,255,0.04)",
              backgroundColor: `${NAV_SUBSECTION_ROW_BG} !important`,
            },
            "& .ag-row-hover": {
              backgroundColor: "rgba(88,166,255,0.12) !important",
            },
            "& .ag-cell": {
              display: "flex",
              alignItems: "center",
              px: 1.2,
            },
            "& .ag-cell-value": {
              width: "100%",
              height: "100%",
              display: "flex",
              alignItems: "center",
            },
          }}
        >
          <AgGridReact
            rowData={rowData}
            columnDefs={columnDefs}
            defaultColDef={defaultColDef}
            rowHeight={42}
            headerHeight={32}
            suppressCellFocus
            suppressContextMenu
            preventDefaultOnContextMenu
            getRowId={(rowParams) => String(rowParams.data?.id || "")}
            onCellContextMenu={onCellContextMenu}
            context={context}
            theme={theme}
          />
        </Box>
      </Box>
    </Box>
  );
}

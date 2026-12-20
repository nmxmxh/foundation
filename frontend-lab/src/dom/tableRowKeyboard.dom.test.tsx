import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { MinimalTable, MinimalThemeProvider } from "@ovasabi/ui-minimal";

type Row = { id: string; name: string };
const rows: Row[] = [
  { id: "a", name: "Alpha" },
  { id: "b", name: "Beta" },
];

const renderTable = (onRowClick?: (row: Row, index: number) => void) =>
  render(
    <MinimalThemeProvider>
      <MinimalTable<Row>
        rows={rows}
        rowKey={(row) => row.id}
        onRowClick={onRowClick}
        columns={[
          { id: "name", header: "Name", cell: (row) => row.name },
          { id: "edit", header: "Edit", cell: (row) => <button type="button">Edit {row.name}</button> },
        ]}
      />
    </MinimalThemeProvider>,
  );

const rowOf = (text: string) => screen.getByText(text).closest("tr") as HTMLTableRowElement;

describe("MinimalTable row activation (dom)", () => {
  afterEach(cleanup);

  it("makes a clickable row focusable and activates it with Enter and Space", () => {
    const onRowClick = vi.fn();
    renderTable(onRowClick);
    const row = rowOf("Beta");
    expect(row.tabIndex).toBe(0);

    fireEvent.keyDown(row, { key: "Enter" });
    fireEvent.keyDown(row, { key: " " });
    expect(onRowClick).toHaveBeenCalledTimes(2);
    expect(onRowClick).toHaveBeenLastCalledWith(rows[1], 1);
  });

  it("ignores other keys and keys pressed inside a control in a cell", () => {
    const onRowClick = vi.fn();
    renderTable(onRowClick);
    const row = rowOf("Alpha");
    fireEvent.keyDown(row, { key: "a" });
    fireEvent.keyDown(row, { key: "Tab" });
    fireEvent.keyDown(screen.getByText("Edit Alpha"), { key: "Enter" });
    expect(onRowClick).not.toHaveBeenCalled();
  });

  it("leaves a row that has no handler out of the tab order", () => {
    renderTable();
    const row = rowOf("Alpha");
    expect(row.hasAttribute("tabindex")).toBe(false);
    expect(row.getAttribute("data-clickable")).toBe("false");
  });
});

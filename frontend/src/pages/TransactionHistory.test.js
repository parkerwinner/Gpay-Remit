import { render, screen, fireEvent, waitFor, act } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import TransactionHistory from "./TransactionHistory";
import * as api from "../services/api";

jest.mock("../services/api");

describe("TransactionHistory Payment Tags (#455)", () => {
  beforeEach(() => {
    jest.useFakeTimers();
    api.getRemittances.mockResolvedValue({
      data: {
        data: [
          {
            id: 1,
            sender_id: 1,
            recipient_id: 2,
            amount: 10000,
            currency: "USD",
            status: "completed",
            created_at: "2026-01-01T00:00:00Z",
            tags: ["family", "rent"],
          },
        ],
        total_count: 1,
      },
    });
    api.getTagSummary.mockResolvedValue({
      data: {
        tags: [
          {
            tag: "family",
            payment_count: 1,
            totals: [
              { asset: "USD", total: 10000 },
              { asset: "XLM", total: 50000000 },
            ],
          },
        ],
      },
    });
    api.autocompleteTags.mockResolvedValue({
      data: {
        tags: [
          { tag: "utilities", count: 4 },
          { tag: "urgent", count: 2 },
        ],
      },
    });
    api.updateRemittanceTags.mockResolvedValue({
      data: { payment_id: 1, tags: ["family", "rent", "utilities"] },
    });
  });

  afterEach(() => {
    jest.useRealTimers();
    jest.clearAllMocks();
  });

  test("renders payment tags and per-asset tag summary", async () => {
    render(
      <MemoryRouter initialEntries={["/transactions"]}>
        <TransactionHistory />
      </MemoryRouter>
    );

    expect(await screen.findByText("Tag Summary (Completed Payments)")).toBeInTheDocument();
    expect(screen.getByText(/100\.00 USD/)).toBeInTheDocument();
    expect(screen.getByText(/5\.0000000 XLM/)).toBeInTheDocument();
  });

  test("shows error state when tag summary fails to load", async () => {
    api.getTagSummary.mockRejectedValueOnce(new Error("Summary unavailable"));
    render(
      <MemoryRouter initialEntries={["/transactions"]}>
        <TransactionHistory />
      </MemoryRouter>
    );

    expect(await screen.findByText("Summary unavailable")).toBeInTheDocument();
  });

  test("supports accessible combobox keyboard navigation, autocomplete, and filter chips", async () => {
    render(
      <MemoryRouter initialEntries={["/transactions"]}>
        <TransactionHistory />
      </MemoryRouter>
    );

    const combobox = await screen.findByRole("combobox", { name: /filter by tags/i });
    expect(combobox).toHaveAttribute("aria-expanded", "false");

    fireEvent.change(combobox, { target: { value: "u" } });
    await act(async () => {
      jest.advanceTimersByTime(260);
    });

    await waitFor(() => expect(api.autocompleteTags).toHaveBeenCalled());
    expect(combobox).toHaveAttribute("aria-expanded", "true");
    expect(screen.getByText("2 tag suggestions available")).toBeInTheDocument();

    // ArrowDown highlights first option, Enter selects it
    fireEvent.keyDown(combobox, { key: "ArrowDown" });
    fireEvent.keyDown(combobox, { key: "Enter" });

    await waitFor(() => {
      expect(api.getRemittances).toHaveBeenCalledWith(1, 20, {}, ["utilities"]);
    });

    // Comma adds free-text tag, Backspace on empty removes last tag
    fireEvent.change(combobox, { target: { value: "travel" } });
    fireEvent.keyDown(combobox, { key: "," });
    await waitFor(() => {
      expect(api.getRemittances).toHaveBeenCalledWith(1, 20, {}, ["utilities", "travel"]);
    });

    fireEvent.keyDown(combobox, { key: "Backspace" });
    await waitFor(() => {
      expect(api.getRemittances).toHaveBeenCalledWith(1, 20, {}, ["utilities"]);
    });
  });
});

describe("TransactionHistory details modal (#514)", () => {
  const tx = {
    id: 42,
    sender_id: 7,
    recipient_id: 9,
    amount: 2500,
    currency: "USD",
    status: "completed",
    created_at: "2026-01-02T00:00:00Z",
    tx_hash: "abc123hash",
    tags: [],
  };

  beforeEach(() => {
    api.getRemittances.mockResolvedValue({ data: { data: [tx], total_count: 1 } });
    api.getTagSummary.mockResolvedValue({ data: { tags: [] } });
    api.autocompleteTags.mockResolvedValue({ data: { tags: [] } });
  });

  afterEach(() => {
    jest.clearAllMocks();
    document.body.style.overflow = "";
  });

  const renderPage = () =>
    render(
      <MemoryRouter initialEntries={["/transactions"]}>
        <TransactionHistory />
      </MemoryRouter>
    );

  const findRow = async () => {
    await screen.findAllByRole("button", { name: "View details for transaction 42" });
    return screen.getAllByRole("button", { name: "View details for transaction 42" })[0];
  };

  test("clicking a row opens the details modal with focus on the close button", async () => {
    renderPage();
    const row = await findRow();
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

    fireEvent.click(row);

    const dialog = screen.getByRole("dialog", { name: "Transaction #42" });
    expect(dialog).toHaveAttribute("aria-modal", "true");
    expect(screen.getByText("abc123hash")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Close transaction details" })).toHaveFocus();
    expect(document.body.style.overflow).toBe("hidden");
  });

  test("Enter on a focused row opens the modal", async () => {
    renderPage();
    const row = await findRow();
    fireEvent.keyDown(row, { key: "Enter" });
    expect(screen.getByRole("dialog")).toBeInTheDocument();
  });

  test("Escape closes the modal and returns focus to the row", async () => {
    renderPage();
    const row = await findRow();
    row.focus();
    fireEvent.click(row);
    expect(screen.getByRole("dialog")).toBeInTheDocument();

    fireEvent.keyDown(window, { key: "Escape" });

    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    expect(row).toHaveFocus();
    expect(document.body.style.overflow).toBe("");
  });

  test("close button, Close action and overlay click all dismiss the modal", async () => {
    renderPage();
    const row = await findRow();

    fireEvent.click(row);
    fireEvent.click(screen.getByRole("button", { name: "Close transaction details" }));
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

    fireEvent.click(row);
    fireEvent.click(screen.getByRole("button", { name: "Close" }));
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

    fireEvent.click(row);
    const overlay = screen.getByRole("dialog");
    fireEvent.mouseDown(overlay);
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  });

  test("Tab is trapped inside the modal", async () => {
    renderPage();
    fireEvent.click(await findRow());

    const closeIcon = screen.getByRole("button", { name: "Close transaction details" });
    const closeAction = screen.getByRole("button", { name: "Close" });

    closeAction.focus();
    fireEvent.keyDown(window, { key: "Tab" });
    expect(closeIcon).toHaveFocus();

    fireEvent.keyDown(window, { key: "Tab", shiftKey: true });
    expect(closeAction).toHaveFocus();
  });
});

import { formatMinorUnits } from '../utils/currency';
// #112 — modal/detail view for a single transaction record.
// #514 — real modal behaviour: overlay styling, focus moves into the dialog,
// Tab stays inside it, Escape/overlay/close button dismiss it and focus
// returns to the row that opened it.
import React, { useEffect, useRef } from "react";

const FOCUSABLE =
  'a[href], button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])';

function TransactionDetails({ transaction, onClose }) {
  const cardRef = useRef(null);
  const closeBtnRef = useRef(null);
  // Keep the latest onClose without re-running the open/close effect when the
  // parent re-renders (it polls every 10 s) and passes a new function.
  const onCloseRef = useRef(onClose);
  onCloseRef.current = onClose;

  const isOpen = Boolean(transaction);

  useEffect(() => {
    if (!isOpen) return undefined;

    const opener = document.activeElement;
    const previousOverflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    closeBtnRef.current?.focus();

    const handleKeyDown = (event) => {
      if (event.key === "Escape") {
        event.preventDefault();
        onCloseRef.current?.();
        return;
      }
      if (event.key !== "Tab" || !cardRef.current) return;
      const focusable = Array.from(cardRef.current.querySelectorAll(FOCUSABLE));
      if (focusable.length === 0) return;
      const first = focusable[0];
      const last = focusable[focusable.length - 1];
      if (event.shiftKey && document.activeElement === first) {
        event.preventDefault();
        last.focus();
      } else if (!event.shiftKey && document.activeElement === last) {
        event.preventDefault();
        first.focus();
      } else if (!cardRef.current.contains(document.activeElement)) {
        event.preventDefault();
        first.focus();
      }
    };

    window.addEventListener("keydown", handleKeyDown);
    return () => {
      window.removeEventListener("keydown", handleKeyDown);
      document.body.style.overflow = previousOverflow;
      if (opener && typeof opener.focus === "function" && document.contains(opener)) {
        opener.focus();
      }
    };
  }, [isOpen]);

  if (!transaction) return null;

  return (
    <div
      role="dialog"
      aria-modal="true"
      aria-labelledby="tx-detail-title"
      className="transaction-details-overlay"
      onMouseDown={(event) => {
        if (event.target === event.currentTarget) onClose();
      }}
    >
      <div className="transaction-details-card" ref={cardRef}>
        <button
          ref={closeBtnRef}
          type="button"
          className="close-btn"
          onClick={onClose}
          aria-label="Close transaction details"
        >
          ✕
        </button>
        <h3 id="tx-detail-title">Transaction #{transaction.id}</h3>
        <dl className="detail-list">
          <dt>Sender ID</dt>
          <dd>{transaction.sender_id}</dd>
          <dt>Recipient ID</dt>
          <dd>{transaction.recipient_id}</dd>
          <dt>Amount</dt>
          <dd>
            {formatMinorUnits(transaction.amount, transaction.currency)} {transaction.currency}
          </dd>
          {transaction.converted_amount && (
            <>
              <dt>Converted</dt>
              <dd>
                {formatMinorUnits(transaction.converted_amount, transaction.target_currency)} {transaction.target_currency}
              </dd>
            </>
          )}
          <dt>Status</dt>
          <dd>
            <span className={`status-badge status-${transaction.status?.toLowerCase()}`}>
              {transaction.status}
            </span>
          </dd>
          {transaction.notes && (
            <>
              <dt>Notes</dt>
              <dd>{transaction.notes}</dd>
            </>
          )}
          {transaction.tx_hash && (
            <>
              <dt>Transaction hash</dt>
              <dd className="tx-hash">{transaction.tx_hash}</dd>
            </>
          )}
          {transaction.tags?.length > 0 && (
            <>
              <dt>Tags</dt>
              <dd>{transaction.tags.join(", ")}</dd>
            </>
          )}
          <dt>Created</dt>
          <dd>{new Date(transaction.created_at).toLocaleString()}</dd>
        </dl>
        <div className="transaction-details-actions">
          <button type="button" className="secondary-btn" onClick={onClose}>
            Close
          </button>
        </div>
      </div>
    </div>
  );
}

export default TransactionDetails;

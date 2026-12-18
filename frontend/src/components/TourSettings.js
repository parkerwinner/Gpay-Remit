// #515 — "Show tour again" option on the Preferences page.
import React, { useState } from "react";
import { isOnboardingCompleted, resetOnboarding } from "./Onboarding";

function TourSettings({ onShowTour }) {
  const [completed, setCompleted] = useState(() => isOnboardingCompleted());

  const handleShowTour = () => {
    resetOnboarding();
    setCompleted(false);
    if (onShowTour) onShowTour();
  };

  return (
    <section className="tour-settings" aria-labelledby="tour-settings-heading">
      <h2 id="tour-settings-heading">Product Tour</h2>
      <p>
        {completed
          ? "You have completed or skipped the product tour, so it no longer opens on each visit."
          : "The product tour will open the next time you load Gpay-Remit."}
      </p>
      <button type="button" className="secondary-btn" onClick={handleShowTour}>
        Show tour again
      </button>
    </section>
  );
}

export default TourSettings;

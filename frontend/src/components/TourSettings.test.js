import React from "react";
import { render, screen, fireEvent } from "@testing-library/react";
import TourSettings from "./TourSettings";
import { ONBOARDING_STORAGE_KEY, markOnboardingCompleted, resetOnboarding } from "./Onboarding";

jest.mock("../services/api");

describe("TourSettings (#515)", () => {
  beforeEach(() => {
    resetOnboarding();
    localStorage.clear();
  });

  test("'Show tour again' clears the completion flag and opens the tour", () => {
    markOnboardingCompleted();
    const onShowTour = jest.fn();
    render(<TourSettings onShowTour={onShowTour} />);

    expect(screen.getByText(/completed or skipped the product tour/i)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Show tour again" }));

    expect(onShowTour).toHaveBeenCalledTimes(1);
    expect(localStorage.getItem(ONBOARDING_STORAGE_KEY)).toBeNull();
    expect(screen.getByText(/will open the next time/i)).toBeInTheDocument();
  });
});

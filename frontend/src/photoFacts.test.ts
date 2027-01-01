import { describe, expect, it } from "vite-plus/test";
import { formatDate } from "./format.js";
import type { PhotoBrowseRow } from "./generated/docbank.js";
import { photoFacts } from "./photoFacts.js";

// The camera's clock, written the way Modified is.
const clock = formatDate("2024-07-11T09:30:00Z", "UTC");
const day = new Intl.DateTimeFormat(undefined, { dateStyle: "medium", timeZone: "UTC" }).format(
  new Date("2024-07-11"),
);

describe("Captured", () => {
  it.each([
    ["2024-07-11T09:30:00+02:00", `${clock} +02:00`],
    ["2024-07-11T09:30:00.25-07:00", `${clock} -07:00`],
    ["2024-07-11T09:30:00Z", `${clock} UTC`],
    ["2024-07-11T09:30:00", clock],
    ["2024-07-11", day],
    ["summer 2024", "summer 2024"],
  ])("shows %s on the camera's clock", (capture_time, shown) => {
    const facts = photoFacts({ capture_time, media_type: "image/jpeg" } as PhotoBrowseRow);
    expect(facts[0]).toEqual(["Captured", shown]);
  });
});

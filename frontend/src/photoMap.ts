export interface MapTiles {
  tile_url: string;
  host: string;
  attribution: string;
  max_zoom: number;
  /** Settings' provider id: geoapify, usgs, custom (config.toml), or off. */
  provider: string;
}
function isMapTiles(value: unknown): value is MapTiles {
  const kinds = {
    tile_url: "string",
    host: "string",
    attribution: "string",
    max_zoom: "number",
    provider: "string",
  };
  return (
    typeof value === "object" &&
    value !== null &&
    Object.entries(kinds).every(([key, kind]) => typeof Reflect.get(value, key) === kind)
  );
}
export function mapTiles(): MapTiles {
  const value = document.querySelector<HTMLMetaElement>('meta[name="docbank-map-tiles"]')?.content;
  if (!value) return { tile_url: "", host: "", attribution: "", max_zoom: 19, provider: "off" };
  const tiles: unknown = JSON.parse(value);
  if (!isMapTiles(tiles)) throw new Error("The embedded map tile settings are invalid.");
  return tiles;
}

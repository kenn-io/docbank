export interface MapTiles {
  tile_url: string;
  host: string;
  attribution: string;
  max_zoom: number;
  /** Settings' provider id: geoapify, usgs, custom (config.toml), or off. */
  provider: string;
}
function isMapTiles(value: unknown): value is MapTiles {
  return (
    typeof value === "object" &&
    value !== null &&
    "tile_url" in value &&
    typeof value.tile_url === "string" &&
    "host" in value &&
    typeof value.host === "string" &&
    "attribution" in value &&
    typeof value.attribution === "string" &&
    "max_zoom" in value &&
    typeof value.max_zoom === "number" &&
    "provider" in value &&
    typeof value.provider === "string"
  );
}
export function mapTiles(): MapTiles {
  const value = document.querySelector<HTMLMetaElement>('meta[name="docbank-map-tiles"]')?.content;
  if (!value) return { tile_url: "", host: "", attribution: "", max_zoom: 19, provider: "off" };
  const tiles: unknown = JSON.parse(value);
  if (!isMapTiles(tiles)) throw new Error("The embedded map tile settings are invalid.");
  return tiles;
}

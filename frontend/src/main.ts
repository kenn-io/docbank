import { mount } from "svelte";
import { startTheme } from "./theme.svelte.js";
import "@kenn-io/kit-ui/theme.css";
import "@kenn-io/kit-ui/themes.css";
import "../palette.css";
import "./app.css";
import App from "./App.svelte";

startTheme();

const target = document.getElementById("app");
if (!target) {
  throw new Error("Docbank web application root is missing");
}

mount(App, { target });

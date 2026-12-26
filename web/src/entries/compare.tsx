import { render } from "preact";
import { ComparePage } from "../pages/ComparePage";

const root = document.getElementById("app");
if (root) render(<ComparePage />, root);

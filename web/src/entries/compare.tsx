import { render } from "preact";
import { loadChart } from "../charts/loader";
import { ComparePage } from "../pages/ComparePage";

void loadChart();
const root = document.getElementById("app");
if (root) render(<ComparePage />, root);

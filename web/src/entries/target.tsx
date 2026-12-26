import { render } from "preact";
import { loadChart } from "../charts/loader";
import { TargetPage } from "../pages/TargetPage";

void loadChart();
const root = document.getElementById("app");
if (root) render(<TargetPage />, root);

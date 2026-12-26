import { render } from "preact";
import { loadChart } from "../charts/loader";
import { OverviewPage } from "../pages/OverviewPage";

void loadChart();
const root = document.getElementById("app");
if (root) render(<OverviewPage />, root);

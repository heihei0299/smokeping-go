import { render } from "preact";
import { OverviewPage } from "../pages/OverviewPage";

const root = document.getElementById("app");
if (root) render(<OverviewPage />, root);

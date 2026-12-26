import { render } from "preact";
import { TargetPage } from "../pages/TargetPage";

const root = document.getElementById("app");
if (root) render(<TargetPage />, root);

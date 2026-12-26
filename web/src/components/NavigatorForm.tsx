import { useEffect, useRef } from "preact/hooks";

export interface NavigatorFormProps {
  action: string;
  hiddenFields: { name: string; value: string }[];
  startDefault?: string;
  endDefault?: string;
  error?: string;
  forceOpen?: boolean;
}

// NavigatorForm keeps the existing GET form semantics: submitting reloads
// the page with start/end query values parsed by the common time parser.
export function NavigatorForm(props: NavigatorFormProps) {
  const detailsRef = useRef<HTMLDetailsElement>(null);
  useEffect(() => {
    if (props.forceOpen && detailsRef.current) detailsRef.current.open = true;
  }, [props.forceOpen]);
  return (
    <details class="time-navigator" id="time-navigator" ref={detailsRef}>
      <summary>时间范围（Navigator）</summary>
      <form method="get" action={props.action} class="time-range-form" id="navigator-form">
        {props.hiddenFields.map((f, i) => (
          <input key={i} type="hidden" name={f.name} value={f.value} />
        ))}
        <label>
          起始时间
          <input
            type="text"
            name="start"
            id="navigator-start"
            placeholder="YYYY-MM-DD HH:MM"
            autocomplete="off"
            defaultValue={props.startDefault ?? ""}
          />
        </label>
        <label>
          结束时间
          <input
            type="text"
            name="end"
            id="navigator-end"
            placeholder="YYYY-MM-DD HH:MM"
            autocomplete="off"
            defaultValue={props.endDefault ?? ""}
          />
        </label>
        <button type="submit" class="button">
          生成 Navigator Graph
        </button>
      </form>
      <p class="navigator-error" id="navigator-error" role="alert">
        {props.error ?? ""}
      </p>
    </details>
  );
}

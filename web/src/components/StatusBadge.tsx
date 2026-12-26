import type { ComponentChildren } from "preact";

export interface StatusBadgeProps {
  statusClass: string;
  label?: string;
  dot?: boolean;
  title?: string;
  class?: string;
}

export function StatusBadge(props: StatusBadgeProps) {
  if (props.dot) {
    return (
      <span
        class={`status-dot status-${props.statusClass}${props.class ? ` ${props.class}` : ""}`}
        aria-hidden="true"
        title={props.title}
      />
    );
  }
  return (
    <span
      class={`status status-${props.statusClass}${props.class ? ` ${props.class}` : ""}`}
      title={props.title}
    >
      {props.label}
    </span>
  );
}

export function EmptyPanel(props: { children: ComponentChildren }) {
  return <section class="panel empty">{props.children}</section>;
}

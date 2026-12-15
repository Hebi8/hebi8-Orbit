import { useEffect, useId, useLayoutEffect, useRef, useState, type ReactNode } from 'react';
import { Check, ChevronDown } from 'lucide-react';

interface Choice<T> {
  id: T;
  label: string;
  count?: number;
}

export function ChoiceMenu<T extends string>({
  label, icon, value, options, onChange, align = 'left',
}: {
  label: string;
  icon?: ReactNode;
  value: T;
  options: readonly Choice<T>[];
  onChange: (id: T) => void;
  align?: 'left' | 'right';
}) {
  const [open, setOpen] = useState(false);
  const wrap = useRef<HTMLDivElement>(null);
  const trigger = useRef<HTMLButtonElement>(null);
  const menu = useRef<HTMLDivElement>(null);
  const id = useId();
  const selected = options.find((opt) => opt.id === value);

  useLayoutEffect(() => {
    if (!open || !menu.current) return;
    const target = menu.current.querySelector<HTMLButtonElement>('[aria-checked="true"]') ?? menu.current.querySelector('button');
    target?.focus();
  }, [open]);

  useEffect(() => {
    if (!open) return;
    const close = () => setOpen(false);
    const outside = (e: MouseEvent) => {
      if (!wrap.current?.contains(e.target as Node)) close();
    };
    document.addEventListener('mousedown', outside);
    window.addEventListener('orbit:dismiss-popovers', close);
    return () => {
      document.removeEventListener('mousedown', outside);
      window.removeEventListener('orbit:dismiss-popovers', close);
    };
  }, [open]);

  const dismiss = () => {
    setOpen(false);
    trigger.current?.focus();
  };

  return (
    <div
      ref={wrap}
      className="arch-drop-wrap"
      onBlur={(e) => {
        if (e.relatedTarget && !e.currentTarget.contains(e.relatedTarget)) setOpen(false);
      }}
      onKeyDown={(e) => {
        if (e.nativeEvent.isComposing || e.keyCode === 229) return;
        if (open && e.key === 'Escape') {
          e.preventDefault();
          e.stopPropagation();
          dismiss();
          return;
        }
        if (!['ArrowDown', 'ArrowUp', 'Home', 'End'].includes(e.key)) return;
        e.preventDefault();
        e.stopPropagation();
        if (!open) {
          setOpen(true);
          return;
        }
        const items = Array.from(menu.current!.querySelectorAll('button'));
        const current = items.indexOf(document.activeElement as HTMLButtonElement);
        const next = e.key === 'Home' ? 0 : e.key === 'End' ? items.length - 1
          : (current + (e.key === 'ArrowDown' ? 1 : -1) + items.length) % items.length;
        items[next].focus();
      }}
    >
      <button
        type="button"
        ref={trigger}
        className={open ? 'arch-drop-btn open' : 'arch-drop-btn'}
        title={label}
        aria-label={label}
        aria-haspopup="menu"
        aria-expanded={open}
        aria-controls={open ? id : undefined}
        onClick={() => setOpen(!open)}
      >
        {icon}
        <span className="ell">{selected?.label ?? value}</span>
        <ChevronDown size={11.5} strokeWidth={1.7} className="muted" />
      </button>
      {open && (
        <div ref={menu} className={'arch-drop-menu align-' + align} role="menu" id={id} aria-label={label}>
          {options.map((opt) => (
            <button
              type="button"
              role="menuitemradio"
              tabIndex={-1}
              key={opt.id}
              className={value === opt.id ? 'arch-drop-item on' : 'arch-drop-item'}
              aria-checked={value === opt.id}
              onClick={() => {
                onChange(opt.id);
                dismiss();
              }}
            >
              <span className="ell">{opt.label}</span>
              <span className="arch-drop-cnt">
                {opt.count}
                {value === opt.id && <Check size={11} strokeWidth={2.2} />}
              </span>
            </button>
          ))}
        </div>
      )}
    </div>
  );
}

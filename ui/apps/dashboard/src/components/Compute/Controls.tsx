import { Input } from '@inngest/components/Forms/Input';
import { Select } from '@inngest/components/Select/Select';
import { RiSearchLine } from '@remixicon/react';
import { useState, useEffect } from 'react';

export function Filter({
  label,
  value,
  options,
  onChange,
}: {
  label: string;
  value: string;
  options: string[];
  onChange: (s: string) => void;
}) {
  const choices = options.map((id) => ({ id, name: id }));
  return (
    <Select
      size="small"
      label={label}
      isLabelVisible={false}
      value={choices.find((c) => c.id === value)}
      onChange={(v) => onChange(v.id)}
    >
      <Select.Button size="small" className="h-[26px] whitespace-nowrap">
        {value}
      </Select.Button>
      <Select.Options className="right-0 max-h-72 overflow-auto">
        {choices.map((option) => (
          <Select.Option key={option.id} option={option}>
            {option.name}
          </Select.Option>
        ))}
      </Select.Options>
    </Select>
  );
}
export function Search({
  label,
  onChange,
}: {
  label: string;
  onChange: (s: string) => void;
}) {
  const [draft, setDraft] = useState('');
  useEffect(() => {
    const timer = setTimeout(() => onChange(draft), 350);
    return () => clearTimeout(timer);
  }, [draft, onChange]);
  return (
    <div className="relative min-w-48 flex-1">
      <RiSearchLine
        className="text-muted pointer-events-none absolute left-2 top-1.5"
        size={16}
      />
      <Input
        aria-label={label}
        type="search"
        inngestSize="small"
        className="h-7 pl-7"
        placeholder={label}
        value={draft}
        onChange={(e) => setDraft(e.target.value)}
      />
    </div>
  );
}

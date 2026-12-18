import { Select } from '@inngest/components/Select/Select';

import type { Role } from './RoleEditor';

export function RoleSelect({
  roles,
  label,
  value,
  placeholder,
  disabled,
  onChange,
}: {
  roles: Pick<Role, 'id' | 'name'>[];
  label: string;
  value: string;
  placeholder: string;
  disabled?: boolean;
  onChange: (role: string) => void;
}) {
  const selected = roles.find((role) => role.id === value);
  return (
    <Select
      label={label}
      isLabelVisible={false}
      value={selected ?? null}
      disabled={disabled}
      onChange={(option) => {
        if (option.id !== value) onChange(option.id);
      }}
    >
      <Select.Button className="h-[30px] gap-2 pl-1.5 pr-3 [&>svg]:shrink-0">
        <span
          className="min-w-0 truncate"
          title={selected?.name ?? placeholder}
        >
          {selected?.name ?? placeholder}
        </span>
      </Select.Button>
      <Select.Options className="left-0 w-full min-w-44 [&>div]:max-h-56 [&>div]:overflow-y-auto">
        {roles.map((role) => (
          <Select.Option key={role.id} option={role}>
            <span className="block whitespace-normal [overflow-wrap:anywhere]">
              {role.name}
            </span>
          </Select.Option>
        ))}
      </Select.Options>
    </Select>
  );
}

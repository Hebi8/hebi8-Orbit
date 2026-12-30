import { WorkbenchIcon } from './WorkbenchIcon';
import type { MachineView } from '../generated/protocol';

export interface DeviceRoleIconProps {
  machine: Pick<MachineView, 'machineId' | 'role' | 'status' | 'transportMode' | 'os'>;
  isActiveDuty?: boolean;
  isCurrentDevice?: boolean;
  size?: number;
}

/** Role is encoded by shape, connectivity by luminance and this device by a single accent point. */
export function DeviceRoleIcon({
  machine,
  isActiveDuty = false,
  isCurrentDevice = false,
  size = 14,
}: DeviceRoleIconProps) {
  const isWorker = machine.role === 'worker' || machine.transportMode === 'ssh_outbound';
  const toneClass =
    machine.status === 'offline' ? 'off' : machine.status === 'degraded' ? 'mid' : 'good';

  const roleHint = isActiveDuty ? '当前主控' : isWorker ? '仅执行机器' : '常规机器';
  const statusHint = machine.status === 'offline' ? '离线' : machine.status === 'degraded' ? '不稳定' : '在线';
  const title = `${roleHint} · ${statusHint}${isCurrentDevice ? ' · 当前设备' : ''}`;

  return (
    <span className={`dev-ico ${toneClass}`} title={title} aria-label={title}>
      <WorkbenchIcon name={isActiveDuty ? 'Crown' : isWorker ? 'Server' : 'Laptop'} size={size} />
      {isCurrentDevice && <span className="dev-self-dot" aria-hidden="true" />}
    </span>
  );
}

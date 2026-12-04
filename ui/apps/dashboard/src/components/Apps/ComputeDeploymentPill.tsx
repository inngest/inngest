import { Pill } from '@inngest/components/Pill';
import { InngestLogoSmall } from '@inngest/components/icons/logos/InngestLogoSmall';

import styles from './ComputePill.module.css';

export function ComputeDeploymentPill() {
  return (
    <Pill
      className={`${styles.computePill} h-[22px] gap-1.5 border border-transparent font-sans text-xs font-normal uppercase leading-4 text-subtle`}
      iconSide="left"
      icon={
        <span aria-hidden="true" className="flex">
          <InngestLogoSmall className="!h-3.5 !w-3.5" />
        </span>
      }
    >
      Deployed on Inngest
    </Pill>
  );
}

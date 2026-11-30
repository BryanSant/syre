import { Pipe, PipeTransform } from '@angular/core';
import { displayId } from '../core/models/ticket-label';

/** An ID as people see it: uppercase (T-81WCJ). Links keep the lowercase ID (SYR-B98N4). */
@Pipe({ name: 'displayId', standalone: true })
export class DisplayIdPipe implements PipeTransform {
  transform(id: string | null | undefined): string {
    return displayId(id);
  }
}

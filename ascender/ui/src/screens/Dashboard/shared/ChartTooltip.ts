import * as d3 from 'd3';
// d3 7.9.2 and later are marked side-effect free, so the bundler drops the
// module that adds transition() and interrupt() to selections unless it is
// imported by name.
import 'd3-transition';
import { i18n } from '@lingui/core';

/**
 * One point on the dashboard's job chart: how many jobs ran and how many of
 * them failed, on one day. The chart plots these and hands one to the tooltip.
 */
export interface ChartPoint {
  /** The day, as the time scale plots it. */
  DATE: Date;
  RAN: number;
  FAIL: number;
  TOTAL: number;
}

/**
 * One of the shapes or labels this tooltip appends, as d3 hands it back.
 *
 * d3 keys a selection on the element it holds and is invariant in it, so each
 * of these names the element it was appended as rather than sharing one loose
 * alias.
 */
type Appended<E extends d3.BaseType> = d3.Selection<
  E,
  unknown,
  HTMLElement,
  unknown
>;

/** What the chart tells the tooltip about itself when it builds one. */
export interface TooltipOptions {
  /** The selector of the chart's container, which the tooltip draws into. */
  svg: string;
  /** The series colours, keyed the way the chart keys them. */
  colors: (series: number) => string;
  label: string;
}

class Tooltip {
  // draw() builds every one of these, and the constructor calls it.
  boundingBox!: Appended<SVGRectElement>;
  boxWidth!: number;
  circleGreen!: Appended<SVGCircleElement>;
  circleRed!: Appended<SVGCircleElement>;
  colors: (series: number) => string;
  date!: Appended<SVGTextElement>;
  failText!: Appended<SVGTextElement>;
  failTextWidth!: number;
  failed!: Appended<SVGTextElement>;
  icon!: Appended<SVGTextElement>;
  jobs!: Appended<SVGTextElement>;
  jobsWidth!: number;
  label: string;
  successText!: Appended<SVGTextElement>;
  successTextWidth!: number;
  successful!: Appended<SVGTextElement>;
  svg: string;
  textWidthThreshold!: number;
  toolTipBase!: Appended<SVGGElement>;
  toolTipPoint!: Appended<SVGRectElement>;

  constructor(opts: TooltipOptions) {
    this.label = opts.label;
    this.svg = opts.svg;
    this.colors = opts.colors;

    this.draw();
  }

  draw() {
    this.toolTipBase = d3.select(`${this.svg} > svg`).append('g');
    this.toolTipBase.attr('id', 'chart-tooltip');
    this.toolTipBase.attr('overflow', 'visible');
    this.toolTipBase.style('opacity', 0);
    this.toolTipBase.style('pointer-events', 'none');
    this.toolTipBase.attr('transform', 'translate(100, 100)');
    this.boxWidth = 145;
    this.textWidthThreshold = 20;

    this.toolTipPoint = this.toolTipBase
      .append('rect')
      .attr('transform', 'translate(10, -10) rotate(45)')
      .attr('x', 0)
      .attr('y', 0)
      .attr('height', 20)
      .attr('width', 20)
      .attr('fill', '#393f44');
    this.boundingBox = this.toolTipBase
      .append('rect')
      .attr('x', 10)
      .attr('y', -41)
      .attr('rx', 2)
      .attr('height', 82)
      .attr('width', this.boxWidth)
      .attr('fill', '#393f44');
    this.circleGreen = this.toolTipBase
      .append('circle')
      .attr('cx', 26)
      .attr('cy', 0)
      .attr('r', 7)
      .attr('stroke', 'white')
      .attr('fill', this.colors(1));
    this.circleRed = this.toolTipBase
      .append('circle')
      .attr('cx', 26)
      .attr('cy', 26)
      .attr('r', 7)
      .attr('stroke', 'white')
      .attr('fill', this.colors(0));
    this.successText = this.toolTipBase
      .append('text')
      .attr('x', 43)
      .attr('y', 4)
      .attr('font-size', 12)
      .attr('fill', 'white')
      .text(i18n._('Successful'));
    this.failText = this.toolTipBase
      .append('text')
      .attr('x', 43)
      .attr('y', 28)
      .attr('font-size', 12)
      .attr('fill', 'white')
      .text(i18n._('Failed'));
    this.icon = this.toolTipBase
      .append('text')
      .attr('fill', 'white')
      .attr('stroke', 'white')
      .attr('x', 24)
      .attr('y', 30)
      .attr('font-size', 12)
      .text('!');
    this.jobs = this.toolTipBase
      .append('text')
      .attr('fill', 'white')
      .attr('x', 137)
      .attr('y', -21)
      .attr('font-size', 12)
      .attr('text-anchor', 'end')
      .text(i18n._('No Jobs'));
    this.successful = this.toolTipBase
      .append('text')
      .attr('fill', 'white')
      .attr('font-size', 12)
      .attr('x', 122)
      .attr('y', 4)
      .attr('id', 'successful-count')
      .text('0');
    this.failed = this.toolTipBase
      .append('text')
      .attr('fill', 'white')
      .attr('font-size', 12)
      .attr('x', 122)
      .attr('y', 28)
      .attr('id', 'failed-count')
      .text('0');
    this.date = this.toolTipBase
      .append('text')
      .attr('fill', 'white')
      .attr('stroke', 'white')
      .attr('x', 20)
      .attr('y', -21)
      .attr('font-size', 12)
      .text(i18n._('Never'));
  }

  handleMouseOver = (event: MouseEvent, data?: ChartPoint) => {
    let success = 0;
    let fail = 0;
    let total = 0;
    const [x, y] = d3.pointer(event);
    const tooltipPointerX = x + 75;

    const formatTooltipDate = d3.timeFormat('%m/%d');
    if (!event) {
      return;
    }

    // draw() appended every one of these, so the nodes are there.
    const toolTipWidth = this.toolTipBase.node()!.getBoundingClientRect().width;
    const chartWidth = (
      d3.select(`${this.svg}> svg`).node() as SVGSVGElement
    ).getBoundingClientRect().width;
    const overflow = 100 - (toolTipWidth / chartWidth) * 100;
    const flipped = overflow < (tooltipPointerX / chartWidth) * 100;
    if (data) {
      success = data.RAN || 0;
      fail = data.FAIL || 0;
      total = data.TOTAL || 0;
      this.date.text(formatTooltipDate(data.DATE));
    }

    this.jobs.text(`${total} ${this.label}`);
    this.jobsWidth = this.jobs.node()!.getComputedTextLength();
    this.failed.text(`${fail}`);
    this.successful.text(`${success}`);
    this.successTextWidth = this.successful.node()!.getComputedTextLength();
    this.failTextWidth = this.failed.node()!.getComputedTextLength();

    const maxTextPerc = (this.jobsWidth / this.boxWidth) * 100;
    const threshold = 40;
    const overage = maxTextPerc / threshold;
    let adjustedWidth;
    if (maxTextPerc > threshold) {
      adjustedWidth = this.boxWidth * overage;
    } else {
      adjustedWidth = this.boxWidth;
    }

    this.boundingBox.attr('width', adjustedWidth);
    this.toolTipBase.attr('transform', `translate(${tooltipPointerX}, ${y})`);
    if (flipped) {
      this.toolTipPoint.attr('transform', 'translate(-20, -10) rotate(45)');
      this.boundingBox.attr('x', -adjustedWidth - 20);
      this.circleGreen.attr('cx', -adjustedWidth);
      this.circleRed.attr('cx', -adjustedWidth);
      this.icon.attr('x', -adjustedWidth - 2);
      this.successText.attr('x', -adjustedWidth + 17);
      this.failText.attr('x', -adjustedWidth + 17);
      this.successful.attr('x', -this.successTextWidth - 20 - 12);
      this.failed.attr('x', -this.failTextWidth - 20 - 12);
      this.date.attr('x', -adjustedWidth - 5);
      this.jobs.attr('x', -this.jobsWidth / 2 - 14);
    } else {
      this.toolTipPoint.attr('transform', 'translate(10, -10) rotate(45)');
      this.boundingBox.attr('x', 10);
      this.circleGreen.attr('cx', 26);
      this.circleRed.attr('cx', 26);
      this.icon.attr('x', 24);
      this.successText.attr('x', 43);
      this.failText.attr('x', 43);
      this.successful.attr('x', adjustedWidth - this.successTextWidth);
      this.failed.attr('x', adjustedWidth - this.failTextWidth);
      this.date.attr('x', 20);
      this.jobs.attr('x', adjustedWidth);
    }

    this.toolTipBase.style('opacity', 1);
    this.toolTipBase.interrupt();
  };

  handleMouseOut = () => {
    this.toolTipBase
      .transition()
      .delay(15)
      .style('opacity', 0)
      .style('pointer-events', 'none');
  };
}

export default Tooltip;
